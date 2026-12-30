#!/usr/bin/env python3
"""Fail unless every ELF file in each image is a static executable for that image's platform.

An image whose binary was built for the other architecture, or with cgo, pulls and schedules
fine and then dies on the first node that starts it ("exec format error", or a dynamic loader
that distroless/static does not have). The release and its dry run check their images here.

  image-elf-check.py --image linux/arm64=ghcr.io/esdmitrii/kconmon-ng-agent@sha256:...
  image-elf-check.py --goreleaser-artifacts dist/artifacts.json
  image-elf-check.py --rootfs linux/amd64=console/linux_amd64

--image reads the image through `docker create --platform` and `docker export` (pulling it if it
is not local; nothing runs). --goreleaser-artifacts checks every docker image goreleaser built
against the goos/goarch it was built for. --rootfs checks an exported filesystem such as a buildx
local output. Every image must hold at least one ELF file under /usr/local/bin.
"""
import argparse
import json
import os
import struct
import subprocess
import sys
import tarfile

ELF_MAGIC = b"\x7fELF"
MACHINES = {"linux/amd64": (62, "x86-64"), "linux/arm64": (183, "aarch64")}
ET_EXEC, ET_DYN = 2, 3
PT_DYNAMIC, PT_INTERP = 2, 3
BIN_DIR = "/usr/local/bin/"


def elf_problems(data: bytes, platform: str) -> list[str]:
    """What keeps an ELF image from running as a static executable on platform."""
    if len(data) < 64:
        return ["truncated ELF header"]
    if data[4] != 2:
        return ["not a 64-bit ELF"]
    if data[5] != 1:
        return ["not little-endian"]
    want, want_name = MACHINES[platform]
    e_type, e_machine = struct.unpack_from("<HH", data, 16)
    (e_phoff,) = struct.unpack_from("<Q", data, 32)
    e_phentsize, e_phnum = struct.unpack_from("<HH", data, 54)
    problems = []
    if e_machine != want:
        names = {m: n for m, n in MACHINES.values()}
        problems.append(f"built for {names.get(e_machine, f'machine {e_machine}')}, want {want_name}")
    if e_type not in (ET_EXEC, ET_DYN):
        problems.append(f"ELF type {e_type} is not an executable")
    if e_phoff + e_phnum * e_phentsize > len(data):
        return problems + ["program headers past the end of the file"]
    for i in range(e_phnum):
        (p_type,) = struct.unpack_from("<I", data, e_phoff + i * e_phentsize)
        if p_type == PT_INTERP:
            problems.append("dynamically linked: it asks for a program interpreter")
        elif p_type == PT_DYNAMIC:
            problems.append("dynamically linked: it has a dynamic section")
    return problems


def rootfs_elves(root: str):
    for dirpath, _, files in os.walk(root):
        for name in files:
            path = os.path.join(dirpath, name)
            if os.path.islink(path) or not os.path.isfile(path):
                continue
            with open(path, "rb") as fh:
                if fh.read(4) != ELF_MAGIC:
                    continue
                fh.seek(0)
                yield "/" + os.path.relpath(path, root), fh.read()


def image_elves(platform: str, ref: str):
    created = subprocess.run(["docker", "create", "--platform", platform, ref],
                             capture_output=True, text=True, check=False)
    if created.returncode != 0:
        raise RuntimeError(f"docker create --platform {platform} {ref}: {created.stderr.strip()}")
    cid = created.stdout.strip()
    try:
        export = subprocess.Popen(["docker", "export", cid], stdout=subprocess.PIPE)
        with tarfile.open(fileobj=export.stdout, mode="r|") as tar:
            for member in tar:
                if not member.isfile():
                    continue
                fh = tar.extractfile(member)
                head = fh.read(4)
                if head == ELF_MAGIC:
                    yield "/" + member.name.removeprefix("./").lstrip("/"), head + fh.read()
        if export.wait() != 0:
            raise RuntimeError(f"docker export of {ref} ({platform}) failed")
    finally:
        subprocess.run(["docker", "rm", cid], capture_output=True, check=False)


def goreleaser_images(path: str) -> list[tuple[str, str]]:
    with open(path) as fh:
        artifacts = json.load(fh)
    images = {}
    for a in artifacts:
        if a.get("type") in ("Docker Image", "Published Docker Image"):
            if not a.get("goos") or not a.get("goarch"):
                raise RuntimeError(f"{a['name']} has no goos/goarch in artifacts.json")
            platform = f"{a['goos']}/{a['goarch']}"
            if platform not in MACHINES:
                raise RuntimeError(f"{a['name']} is built for {platform}, which this check does not know")
            images[a["name"]] = platform
    if not images:
        raise RuntimeError(f"{path} lists no docker image")
    return [(platform, name) for name, platform in sorted(images.items())]


def platform_ref(value: str) -> tuple[str, str]:
    platform, sep, ref = value.partition("=")
    if not sep or not ref:
        raise argparse.ArgumentTypeError(f"want PLATFORM=REF, got {value!r}")
    if platform not in MACHINES:
        raise argparse.ArgumentTypeError(f"platform {platform!r} is not one of {', '.join(MACHINES)}")
    return platform, ref


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--image", action="append", default=[], type=platform_ref, metavar="PLATFORM=REF")
    ap.add_argument("--rootfs", action="append", default=[], type=platform_ref, metavar="PLATFORM=DIR")
    ap.add_argument("--goreleaser-artifacts", metavar="ARTIFACTS_JSON")
    args = ap.parse_args()

    targets = [(p, r, image_elves) for p, r in args.image]
    targets += [(p, r, lambda _p, root: rootfs_elves(root)) for p, r in args.rootfs]
    if args.goreleaser_artifacts:
        try:
            targets += [(p, r, image_elves) for p, r in goreleaser_images(args.goreleaser_artifacts)]
        except (RuntimeError, OSError, ValueError, KeyError) as exc:
            print(f"::error::{args.goreleaser_artifacts}: {exc}")
            return 1
    if not targets:
        ap.error("nothing to check: give --image, --rootfs or --goreleaser-artifacts")

    failed = 0
    for platform, ref, elves in targets:
        found_bin = False
        try:
            for path, data in elves(platform, ref):
                found_bin |= path.startswith(BIN_DIR)
                problems = elf_problems(data, platform)
                if problems:
                    failed += 1
                    print(f"::error::{ref} ({platform}) {path}: {'; '.join(problems)}")
                else:
                    print(f"ok {platform} {ref} {path}: static {MACHINES[platform][1]}")
        except (RuntimeError, OSError, tarfile.TarError) as exc:
            failed += 1
            print(f"::error::{ref} ({platform}): {exc}")
            continue
        if not found_bin:
            failed += 1
            print(f"::error::{ref} ({platform}) has no ELF file under {BIN_DIR}")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())

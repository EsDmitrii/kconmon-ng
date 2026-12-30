"""Recheck battery mutants against the current checkout using gate step 7."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import shutil
import sys
import time

import yaml

from sharding import shard

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))
import gate  # noqa: E402


def jobs(names):
    paths = set()
    for name in names:
        for item in name.split(","):
            path = Path(item)
            if not path.is_file():
                path = HERE / "battery" / (item if item.endswith(".yaml") else item + ".yaml")
            paths.add(path.resolve())
    for path in sorted(paths or (HERE / "battery").glob("*.yaml")):
        manifest = yaml.safe_load(path.read_text()) or {}
        engines = manifest.get("engines", ["prometheus", "vmalert"])
        if isinstance(engines, str):
            engines = [e.strip() for e in engines.split(",")]
        if not engines or set(engines) - {"prometheus", "vmalert"}:
            raise ValueError(f"{path}: invalid engines {engines!r}")
        for mutant in manifest.get("mutants") or []:
            yield path.stem, engines, mutant


def check(job):
    task, engines, mutant = job
    start = time.monotonic()
    row = dict(manifest=task, id=mutant.get("id"), cell=mutant.get("cell"), engines=engines,
               status="error", results=[])
    runner = gate.Gate(argparse.Namespace(task=task, base="HEAD"))
    try:
        # Step 7 removes its previous copy by id. Keep both paths inside this job.
        key = str(mutant["id"])
        if key in ("", ".", "..") or "/" in key or ".." in Path(mutant.get("file", "")).parts:
            raise ValueError("unsafe mutant id or file")
        runner.jobs = 1
        runner.engines = ",".join(engines)
        head = {}
        status, detail, results = runner.check_mutant(mutant, head)
        row["phase"] = "head" if any(results is r for r in head.values()) else "mutated"
        row["results"] = [
            dict(cell=spec.removeprefix(str(HERE / "scenarios") + "/"), engine=engine, status=state)
            for spec, by_engine in results.items() for engine, (state, _) in by_engine.items()
        ]
        row.update(status=status, detail=detail)
    except (OSError, ValueError, KeyError, TypeError, RuntimeError) as exc:
        row["detail"] = f"{type(exc).__name__}: {exc}"
    finally:
        shutil.rmtree(runner.tmp, ignore_errors=True)
    row["seconds"] = round(time.monotonic() - start, 3)
    return row


def report(rows):
    lines = []
    for row in rows:
        cells = " ".join(f"{r['cell']} {r['engine']}={r['status']}" for r in row["results"])
        if not cells:
            cells = f"{row['cell']} ({','.join(row['engines'])} did not run)"
        elif row["phase"] == "head":
            cells = "head " + cells
        lines.append(f"{row['manifest']}/{row['id']} {row['status']} {cells} {row['seconds']:.3f}s")
        if row["status"] == "error" or not row["results"]:
            lines.append("  " + row["detail"])
    counts = {s: sum(r["status"] == s for r in rows) for s in ("killed", "survived", "error")}
    lines.append(" ".join(f"{s}={count}" for s, count in counts.items()))
    return "\n".join(lines)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifests", nargs="+", default=[], help="task names or YAML paths, comma or space separated")
    parser.add_argument("-j", type=int, default=2, help="concurrent mutants (one simulator worker each)")
    parser.add_argument("--shard", type=shard, default="1/1", metavar="K/N", help="one-based shard")
    parser.add_argument("--json", type=Path, metavar="OUT", help="write JSON results here")
    parser.add_argument("--out", type=Path, metavar="DIR", help="save mutall.txt and default mutall.json here")
    args = parser.parse_args(argv)
    if args.j < 1:
        parser.error("-j must be positive")
    try:
        selected = list(jobs(args.manifests))[args.shard]
    except (OSError, ValueError, yaml.YAMLError) as exc:
        parser.error(str(exc))
    if not selected:
        parser.error("no mutations selected for this shard")
    with ThreadPoolExecutor(max_workers=args.j) as pool:
        rows = list(pool.map(check, selected))
    summary = report(rows)
    print(summary)
    if args.out:
        args.out.mkdir(parents=True, exist_ok=True)
        (args.out / "mutall.txt").write_text(summary + "\n")
        args.json = args.json or args.out / "mutall.json"
    if args.json:
        args.json.parent.mkdir(parents=True, exist_ok=True)
        args.json.write_text(json.dumps(rows, indent=2) + "\n")
    return int(any(row["status"] != "killed" for row in rows))


if __name__ == "__main__":
    sys.exit(main())

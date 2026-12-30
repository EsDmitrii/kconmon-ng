"""Replay a saved Prometheus episodes test. Never changes the normal gate or result files."""
import argparse
import copy
import hashlib
import json
import os
from pathlib import Path
import tempfile

import gen
import sim
import yaml


CAP = "err: query processing would load too many samples into memory in query execution"


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def check_scenario(saved, sc, world, ruleset):
    # Saved rules already lost unasserted annotations. They may originally
    # have referenced extra input series, so regenerate the full model.
    full = copy.copy(ruleset)
    full.metric_names = lambda: None
    with tempfile.TemporaryDirectory() as tmp:
        path, _ = gen.write_test(sc, world, full, "prometheus", tmp, episodes=True)
        expected = yaml.safe_load(Path(path).read_text())
    expected.pop("rule_files")
    actual_test, = saved["tests"]
    expected_test, = expected["tests"]
    actual = actual_test.pop("input_series")
    model = {item["series"]: item for item in expected_test.pop("input_series")}
    names = ruleset.metric_names()
    for item in actual:
        if model.pop(item["series"], None) != item:
            raise ValueError("input series differ from the scenario")
    if saved != expected or any(names is None or key.split("{", 1)[0] in names
                                or key.startswith((gen.SENTINEL, gen.RULE_HOLE)) for key in model):
        raise ValueError("saved test does not match the scenario")


def check_build(build):
    binaries = [(build / f"promtool-{kind}") for kind in ("control", "diagnostic")]
    hashes = {p.name: digest(p) for p in binaries}
    manifest = "".join(f"{sha}  {name}\n" for name, sha in hashes.items())
    if (build / "SHA256SUMS").read_text() != manifest or len(set(hashes.values())) != 2:
        raise ValueError("expected two distinct binaries matching SHA256SUMS")
    return hashes


def replay(build, test, spec, out):
    scenario = Path(spec.rpartition("@")[0] if "@" in os.path.basename(spec) else spec)
    spec_sha = digest(scenario)
    sc = sim.Scenario.load(spec)
    test = test.resolve()
    if test.name != f"{sc.name}.prometheus.episodes.test.yaml":
        raise ValueError(f"expected saved episodes input for {sc.name}")
    raw = test.read_bytes()
    saved = yaml.safe_load(raw)
    rules, = map(Path, saved.pop("rule_files"))
    if not rules.is_absolute() or rules.name != test.name.replace(".test.yaml", ".rules.yaml"):
        raise ValueError("expected the original absolute path to this scenario's rules")
    inputs = {str(test): hashlib.sha256(raw).hexdigest(), str(rules): digest(rules)}
    hashes = check_build(build)
    ruleset = gen.RuleSet.load(str(rules))
    world = sim.simulate(sc)
    check_scenario(saved, sc, world, ruleset)
    out.mkdir()
    report = {"spec": spec, "spec_sha256": spec_sha, "inputs": inputs}
    checked = {**inputs, str(scenario): spec_sha}
    for kind in ("control", "diagnostic"):
        filename = f"promtool-{kind}"
        binary = (build / filename).resolve()
        if digest(binary) != hashes[filename]:
            raise RuntimeError("binary changed before replay")
        if any(digest(Path(p)) != sha for p, sha in checked.items()):
            raise RuntimeError("input changed before replay")
        original = os.environ.get("PROMTOOL")
        try:
            os.environ["PROMTOOL"] = str(binary)
            rc, output = gen.run_tool("prometheus", str(test))
        finally:
            if original is None:
                os.environ.pop("PROMTOOL", None)
            else:
                os.environ["PROMTOOL"] = original
        (out / f"{kind}.log").write_text(output)
        if any(digest(Path(p)) != sha for p, sha in checked.items()):
            raise RuntimeError("input changed during replay")
        if digest(binary) != hashes[filename]:
            raise RuntimeError("binary changed during replay")
        status, records, note, problems, episodes = gen.episode_verdict(
            rc, output, sc, ruleset, "prometheus", world)
        if rc not in (0, 1):
            status, note = "ERROR", f"promtool exited with code {rc}"
        report[kind] = dict(sha256=hashes[filename], rc=rc, status=status, note=note,
                            records=records, problems=problems, episodes=episodes)
        (out / "report.json").write_text(json.dumps(report, indent=2) + "\n")
        print(sc.name, kind, status, note, flush=True)
        if kind == "control" and not (rc == 1 and status == "ERROR" and note.endswith(CAP)):
            raise SystemExit("control did not reproduce the sample limit")
    if status != "PASS":
        raise SystemExit("diagnostic failed, see report.json")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("build", type=Path)
    parser.add_argument("test", type=Path)
    parser.add_argument("spec", help="scenario.yaml or scenario.yaml@profile")
    parser.add_argument("out", type=Path, help="new directory for both logs and report.json")
    replay(**vars(parser.parse_args()))

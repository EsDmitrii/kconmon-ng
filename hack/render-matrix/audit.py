#!/usr/bin/env python3
"""Run from anywhere with Python + PyYAML. Emits JSON lines, exits 1 on findings.

Set VMALERT_TOOL to the binary if off PATH. KUBECONFORM is optional.
Three workers, each runs one child at a time. Temporary files stay here.
"""
import itertools
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from concurrent.futures import ThreadPoolExecutor

import yaml

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
CHART = ROOT / "charts/kconmon-ng"
TEST = ROOT / "hack/rules-test"
sys.dont_write_bytecode = True
sys.path.insert(0, str(TEST))
import lint

VM = os.getenv("VMALERT_TOOL", "vmalert-tool")
KUBE = os.getenv("KUBECONFORM") or shutil.which("kubeconform")
LOAD = getattr(yaml, "CSafeLoader", yaml.SafeLoader)
PR = "prometheusRule."
SM = "serviceMonitor.enabled"
BASE = {PR+"enabled": True, SM: True}
FULL = {**BASE, "console.enabled": True, PR+"resolution": "15s"}
GROUP = ["clusterNetworkDown", "zonePartition", "nodesUnreachable", "clusterNetworkDegraded"]
OLD_ERROR = "prometheusRule.kconmonAgentsMissing.for (10m) is above"


def toggles(names):
    return {PR+name+".enabled": False for name in names}


def cases():
    yield "known", {**BASE, **toggles(["nodeNetworkDown"])}
    yield "defaults", {}
    yield "no-resolution", {PR+"enabled": True}, None, "prometheusRule.resolution is empty and the chart's ServiceMonitor is off"
    yield "no-node-cidrs", {**BASE, "agent.hostNetwork": True, "networkPolicy.enabled": True}, None, (
        "agent.hostNetwork and networkPolicy.enabled are both true but networkPolicy.nodeCidrs is empty")
    values = yaml.safe_load((CHART/"values.yaml").read_text())["prometheusRule"]
    alerts = [k for k, v in values.items() if isinstance(v, dict) and ("enabled" in v or k == "kconmonConsoleDown")]
    yield "all", FULL
    yield "anchors", {**FULL, "config.checkers.uplink.anchors": [
        {"name": "first", "address": "192.0.2.1"}, {"name": "second", "address": "192.0.2.2"}]}
    yield "all-off", {**FULL, **toggles(alerts)}
    for name in alerts:
        yield "off-"+name, {**FULL, **toggles([name])}
    # Each pair of alert switches gets TT, TF, FT above and FF below.
    for name in alerts:
        yield "only-"+name, {**FULL, **toggles(k for k in alerts if k != name), PR+name+".enabled": True}
    for bits in itertools.product([False, True], repeat=len(GROUP)+1):
        keys = GROUP + ["nodeNetworkDown"]
        yield "groups-"+''.join(str(int(b)) for b in bits), {
            **FULL, **{PR+k+".enabled": b for k, b in zip(keys, bits)}}
    for path in sorted((CHART/"ci").glob("*-values.yaml")):
        yield "raw-"+path.stem, {}, path
        for console in [False, True]:
            yield f"{path.stem}-{console}", {PR+"enabled": True, PR+"resolution": "15s",
                                              "console.enabled": console}, path

    # Ten distinct nonzero binary masks give pairwise coverage by parity.
    # Cross all rows with each policy. Exercise both rule transports together on VM.
    for policy in ("off", "standard", "cilium"):
        for i in range(16):
            minute, sm, vm, host, console, sparse, uplink, icmp, external, down = [
                bool((i & mask).bit_count() % 2) for mask in range(1, 11)]
            opts = {PR+"enabled": True, PR+"resolution": "1m" if minute else "15s",
                    SM: sm, PR+"evalDelay": "30s" if vm else "0s",
                    "agent.hostNetwork": host, "console.enabled": console,
                    "networkPolicy.enabled": policy != "off",
                    "config.checkers.uplink.enabled": uplink, "config.checkers.icmp.enabled": icmp,
                    PR+"nodeNetworkDown.enabled": down}
            if vm:
                opts[PR+"kinds"] = ["PrometheusRule", "ConfigMap"]
            if sparse:
                opts["topology.mode"] = "sparse"
            if policy != "off":
                opts["networkPolicy.ciliumKubeAPIEgress"] = policy == "cilium"
                if host:
                    opts["networkPolicy.nodeCidrs"] = ["10.0.0.0/8"]
            if external:
                opts.update({"controller.externalGateway.enabled": True,
                             "controller.externalGateway.tls.secretName": "gw-tls",
                             "controller.externalGateway.bootstrapToken.secretName": "gw-token",
                             "scrapeConfig.externalAgents.enabled": True,
                             "scrapeConfig.externalAgents.jobName": "bare.hosts"})
                if policy != "off":
                    opts["networkPolicy.externalAgentCidrs"] = ["203.0.113.0/24"]
            yield f"{policy}-{i}", opts
    yield "reuse-refusal", BASE, None, OLD_ERROR
    for console in [False, True]:
        opts = {**BASE, "console.enabled": console}
        yield f"fresh-{console}", opts
        yield f"reuse-{console}", {**opts, PR+"kconmonAgentsMissing.for": "1m"}


def nested(opts):
    values = {}
    for key, value in sorted(opts.items()):
        *parents, field = key.split(".")
        obj = values
        for parent in parents:
            obj = obj.setdefault(parent, {})
        obj[field] = value
    return values


def indexed(groups):
    out = {}
    for group in groups:
        for rule in group["rules"]:
            key = "alert "+rule["alert"] if "alert" in rule else "record "+rule["record"]
            name, n = key, 1
            while name in out:
                n += 1
                name = f"{key}#{n}"
            out[name] = rule
    return out


def differences(a, b):
    # Same field granularity and duplicate numbering as render-and-test.sh.
    for key in sorted(a.keys() | b.keys()):
        if key not in a or key not in b:
            yield key + (": missing" if key not in b else ": added")
            continue
        for field in sorted(a[key].keys() | b[key].keys()):
            x, y = a[key].get(field), b[key].get(field)
            if isinstance(x, dict) and isinstance(y, dict):
                for sub in sorted(x.keys() | y.keys()):
                    if x.get(sub) != y.get(sub):
                        yield f"{key}: {field}.{sub}"
            elif x != y:
                yield f"{key}: {field}"


def run(args, data=None):
    return subprocess.run(args, text=True, capture_output=True, input=data, timeout=120)


def check(tmp, name, opts, fixture=None, refusal=None):
    folder = tmp/name
    folder.mkdir()
    result = dict(case=name, values=nested(opts), errors=[])
    errors = result["errors"]
    chart = tmp/"reuse" if name.startswith("reuse-") else CHART
    args = ["helm", "template", "audit", chart]
    if fixture:
        args.extend(["-f", fixture])
        result["fixture"] = fixture.name
    render = run([*args, "-f", "-"], json.dumps(result["values"]))
    if render.returncode:
        if refusal and refusal in render.stderr:
            result["refused"] = render.stderr.strip()
        else:
            errors.append(render.stderr.strip())
        return result
    if refusal:
        errors.append("missing refusal: "+refusal)
    docs = [d for d in yaml.load_all(render.stdout, Loader=LOAD) if d]
    if KUBE:
        for version in ("1.30.0", "1.35.0"):
            k = run([KUBE, "-n", "1", "-cache", tmp/"cache", "-summary", "-strict",
                     "-skip", "PrometheusRule,ServiceMonitor,ScrapeConfig,CiliumNetworkPolicy,GrafanaDashboard",
                     "-kubernetes-version", version], render.stdout)
            result[version] = k.stdout.strip()
            if k.returncode:
                errors.append(version+" "+k.stdout+k.stderr)
    groups = [g for d in docs if d["kind"] == "PrometheusRule" for g in d["spec"]["groups"]]
    enabled = opts.get(PR+"enabled", False)
    if name.startswith("raw-"):
        enabled = yaml.safe_load(fixture.read_text()).get("prometheusRule", {}).get("enabled", False)
    if bool(groups) != enabled:
        errors.append("unexpected PrometheusRule presence or absence")
    required = ["NodeUplinkDegraded"] if name in ("all", "anchors", "only-nodeUplinkDegraded") else []
    for finding in lint.lint_records(groups, required):
        errors.append(f"{finding.group}/{finding.rule}: {finding.check}: {finding.message}")
    if not groups:
        return result
    if PR+"kinds" in opts:
        copies = [yaml.load(d["data"]["kconmon-ng-rules.yaml"], Loader=LOAD)["groups"]
                  for d in docs if d["kind"] == "ConfigMap" and "kconmon-ng-rules.yaml" in d.get("data", {})]
        if copies != [groups]:
            errors.append("ConfigMap rules missing or different")
    rules = indexed(groups)
    result["rules"] = len(rules)
    alerts = sorted(r["alert"] for r in rules.values() if "alert" in r)
    result["alerts"] = alerts
    if name.startswith("only-") and not alerts and not required:
        errors.append(name[5:]+".enabled=true emitted no alert")
    if opts.get(PR+"nodeNetworkDown.enabled") is False and "NodeNetworkDown" in alerts:
        errors.append("disabled NodeNetworkDown still present")
    path = folder/"rules.yaml"
    path.write_text(yaml.dump({"groups": groups}, Dumper=getattr(yaml, "CSafeDumper", yaml.SafeDumper)))
    test = folder/"test.yaml"
    test.write_text("""rule_files: [rules.yaml]
evaluation_interval: 30s
tests:
  - interval: 30s
    input_series: []
    metricsql_expr_test:
      - expr: vector(1)
        eval_time: 0s
        exp_samples:
          - labels: "{}"
            value: 1
""")
    for args in (["promtool", "check", "rules", path],
                 [VM, "unittest", "--disableAlertgroupLabel", "--files", test]):
        p = run(args)
        if p.returncode or "SUCCESS" not in p.stdout+p.stderr:
            errors.append(str(args[0])+": "+p.stdout+p.stderr)
    return result


def main():
    if not KUBE:
        print("Skipping kubeconform (not found)", file=sys.stderr)
    with tempfile.TemporaryDirectory(dir=HERE) as directory:
        tmp = Path(directory)
        (tmp/"cache").mkdir()
        shutil.copytree(CHART, tmp/"reuse")
        shutil.copyfile(ROOT/"hack/alert-sim/baseline/values-2.5.2.yaml", tmp/"reuse/values.yaml")
        expected = [s for s in (TEST/"reuse-2.5.2.expected").read_text().splitlines() if not s.startswith("#")]
        failed = 0
        with ThreadPoolExecutor(3) as pool:
            for result in pool.map(lambda row: check(tmp, *row), cases()):
                name = result["case"]
                if name == "all":
                    baseline = result.get("alerts", [])
                if name.startswith("off-") and baseline and baseline == result.get("alerts"):
                    result["errors"].append(name[4:]+".enabled=false removed no alert")
                if name in ("reuse-True", "reuse-False"):
                    paths = [tmp/(prefix+name[5:])/"rules.yaml" for prefix in ("fresh", "reuse")]
                    if all(p.exists() for p in paths):
                        result["diff"] = list(differences(*(indexed(yaml.safe_load(p.read_text())["groups"]) for p in paths)))
                        if result["diff"] != expected:
                            result["errors"].append("reuse-2.5.2.expected mismatch")
                    else:
                        result["errors"].append("cannot compare upgrade")
                print(json.dumps(result, sort_keys=True), flush=True)
                failed += bool(result["errors"])
        return int(bool(failed))


if __name__ == "__main__":
    sys.exit(main())

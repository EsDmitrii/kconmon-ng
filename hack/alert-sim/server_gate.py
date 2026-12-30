"""Second executor for an episodes fixture that exhausted promtool's test-only sample budget."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request

import yaml

STOCK = "45a75c8a8e24b3eb2778110ab21ead3c896c6fa2a2b5cf7ebdfd7e695f0d13ed"
SERVER = "5c1b9190ffd8ef8f094d47237699886995c3783fd14db1bb93c3092394b998ca"
DRIVER = "99f33e2380324dab61f3759ffa94205c4eff51cd65438e7a19f1fb44837fef45"
CAP = "err: query processing would load too many samples into memory in query execution"
MEDIAN = ("kconmon:pair_loss:median15m",)
LIMIT = re.compile(r"rule: ([\w:]+), time: ([0-9hms]+), " + re.escape(CAP))
# Larger fixtures can exhaust several rules on the same evaluation.
# Require the complete set from that tick and independent shadow evidence for each.
LOSS = ("NodeNetworkDegraded", "TCPChecksFailing", "UDPLossHigh")
# Stock stops at the first capped tick. The full shadow run must still
# account for all three loss rules, including those capped only later.
LOSS_TICKS = {
    "planned-reboots-13-cordoned@60s": "7m30s",
    "cluster-partial-3m30s@60s": "5m0s",
}
TCP = ("TCPChecksFailing", "kconmon:pair_tcp_only_down:bool")
LARGE_FIXTURES = {
    "01-rollout-sparse125-pull-60s": TCP,
    "14-segment-isolated-sparse125": TCP,
    "segment-isolated-three-nodes@60s": TCP,
    "node-loss-10pct-12m@60s": TCP,
    "sparse-dead-targets@60s": ("PairNetworkDown", "UDPLossHigh"),
}
# An episodes test deliberately asks for silence at every step to obtain the observed alerts.
ITEM = r"\d+:\s+Labels:\{[^\n]*\}\s+Annotations:\{[^\n]*\}"
OBSERVATION = re.compile(
    r"alertname: \w+, time: [0-9hms]+,\s+exp:\[\],\s+got:\[\s+"
    + ITEM + r"(?:,\s+" + ITEM + r")*\s+\]\s*"
)


def stock_errors(rc, log):
    if rc != 1 or log.count("FAILED:") != 1:
        return None
    header, body = log.split("FAILED:")
    if not re.fullmatch(r"Processing test file: [^\n]+\s*", header):
        return None
    body = body.strip()
    while observation := OBSERVATION.match(body):
        body = body[observation.end():]
    if log.count(", err:") != len(body.splitlines()):
        return None
    return body


def boundary(rc, log, scenario=None):
    body = stock_errors(rc, log)
    return limit_reason(body, scenario) if body else None


def sample_limit(rc, log):
    """Describe a stock resource failure without authorizing a replay."""
    body = stock_errors(rc, log)
    if not body:
        return None
    hits = [LIMIT.fullmatch(line.strip()) for line in body.splitlines()]
    if not all(hits) or len({hit[2] for hit in hits}) != 1:
        return None
    return {"time": hits[0][2], "rules": sorted(hit[1] for hit in hits)}


def limit_reason(body, scenario):
    hits = [LIMIT.fullmatch(line.strip()) for line in body.splitlines()]
    if not hits or not all(hits):
        return None
    names = tuple(sorted(hit[1] for hit in hits))
    if scenario in LOSS_TICKS:
        if names != ("NodeNetworkDegraded",) or hits[0][2] != LOSS_TICKS[scenario]:
            return None
        return body, hits[0][2], LOSS
    if names != MEDIAN and names != LARGE_FIXTURES.get(scenario):
        return None
    if len({hit[2] for hit in hits}) != 1:
        return None
    if names == TCP and hits[0][2] != "1m0s":
        return None
    return body, hits[0][2], names


def evidence_directory(path):
    root = Path(os.environ["ALERT_SIM_SERVER_TEST"]).resolve() / "evidence"
    # A battery evaluates the same spec against the head and several mutants
    # in parallel. Share the verified executable, keep each run's evidence.
    if os.environ.get("ALERT_SIM_ISOLATE_REPLAYS") == "1":
        root.mkdir(parents=True, exist_ok=True)
        return Path(tempfile.mkdtemp(dir=root, prefix=Path(path).stem + "-"))
    directory = root / Path(path).stem
    directory.mkdir(parents=True, exist_ok=False)
    return directory


def rejected(path, log, note):
    # The normal summary retains only the first rule error. Expose all
    # errors when a cap occurs alongside a different failure.
    errors = [line.strip() for line in log.splitlines() if ", err:" in line]
    detail = "\n".join(errors) or note
    try:
        directory = evidence_directory(path)
        (directory / "stock.log").write_text(log)
    except OSError as exc:
        return f"{detail}\ncould not preserve stock log: {exc}"
    return detail


def digest(path):
    with open(path, "rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def require(ok, message):
    if not ok:
        raise ValueError(message)


def executable(directory):
    # Compile only on shards that actually hit the cap. A process pool can hit it concurrently.
    import fcntl
    directory.mkdir(parents=True, exist_ok=True)
    target = directory / "server-test"
    with (directory / "build.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if not target.exists():
            script = Path(__file__).resolve().with_name("server_build.py")
            subprocess.run([sys.executable, script], cwd=directory, check=True, timeout=900)
        require(digest(target) == DRIVER, "unverified test driver")
    return target


def coverage(output, expected, assertions, required=MEDIAN):
    def counts(pattern):
        lines = re.findall("^" + pattern + "$", output, re.MULTILINE)
        require(len(lines) == 1, "missing or repeated coverage line")
        return lines[0]

    rules, live = map(int, counts(r"Evaluated (\d+) rule vectors \((\d+) nonempty\)"))
    templates, filled = map(int, counts(r"Evaluated (\d+) template vectors \((\d+) nonempty\)"))
    checks = int(counts(r"Evaluated (\d+) assertion vectors"))
    matched, limited, names = counts(r"Shadow (\d+) matched, (\d+) limited map\[(.*)\]")
    matched, limited = int(matched), int(limited)
    by_rule = {}
    for entry in names.split():
        name, value = entry.rsplit(":", 1)
        require(name and name not in by_rule and value.isdecimal() and int(value) > 0,
                "invalid or repeated shadow rule count")
        by_rule[name] = int(value)
    require(all(by_rule.get(name, 0) > 0 for name in required) and sum(by_rule.values()) == limited,
            "stock cap was not reproduced")
    require(rules == expected and 0 < live <= rules and 0 <= filled <= templates and checks == assertions
            and matched + limited == rules + templates + checks, "incomplete query coverage")
    return dict(rules=rules, templates=templates, assertions=checks, matched=matched, limited=by_rule)


def fixture(path):
    test = Path(path).resolve()
    rules = test.with_name(test.name.removesuffix(".test.yaml") + ".rules.yaml")
    return {f.name: digest(f) for f in (test, rules)}


def replay(path, stock_log, hit, sc, world, ruleset, gen, original):
    from replay_promtool import check_scenario
    import sim
    test = Path(path).resolve()
    directory = Path(os.environ["ALERT_SIM_SERVER_TEST"]).resolve()
    evidence = evidence_directory(test)
    (evidence / "stock.log").write_text(stock_log)
    stock = shutil.which(os.environ.get("PROMTOOL", "promtool"))
    server = shutil.which("prometheus")
    require(stock and server and digest(stock) == STOCK and digest(server) == SERVER, "unverified release")
    driver = executable(directory)
    saved = yaml.safe_load(test.read_text())
    rule_file, = saved.pop("rule_files")
    rule_data = yaml.safe_load(Path(rule_file).read_text())
    group, = saved["tests"]
    hashes = {f.name: digest(f) for f in (test, Path(rule_file))}
    require(hashes == original, "fixture changed since stock run")
    last = max(sim.dur(str(t["eval_time"])) for key in ("alert_rule_test", "promql_expr_test")
               for t in group.get(key, []))
    expected = sum(len(g["rules"]) for g in rule_data["groups"]) * (last // sim.dur(saved["evaluation_interval"]) + 1)
    check_scenario(saved, sc, world, ruleset)
    start = time.monotonic()
    rc, out = run(test, server, driver, evidence / "server.log")
    (evidence / "driver.log").write_text(out)
    require(hashes == {f.name: digest(f) for f in (test, Path(rule_file))}, "fixture changed")
    require(rc in (0, 1) and not re.search(r"err:|mismatch|panic:|incomplete evaluation|unsupported", out),
            "server or shadow failed")
    metrics = coverage(out, expected, len(group["promql_expr_test"]), hit[2])
    cutoff = sim.dur(hit[1])
    before = gen.parse_output(stock_log)
    require(before == [r for r in gen.parse_output(out) if r["t"] < cutoff], "prior observations differ")
    status = gen.episode_verdict(rc, out, sc, ruleset, "prometheus", world)
    require(status[0] in ("PASS", "FAIL"), "server episode oracle failed")
    report = dict(stock="ERROR", reason=hit[0], server=status[0], hashes=hashes, previous=len(before),
                  seconds=round(time.monotonic() - start, 2), **metrics)
    (evidence / "result.json").write_text(json.dumps(report, indent=2) + "\n")
    return status, out, report


def reserve():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    return s

def run(test, server, driver, log):
    with tempfile.TemporaryDirectory() as tmp, reserve() as s1, reserve() as s2:
        read, web = ("127.0.0.1:" + str(s.getsockname()[1]) for s in (s1, s2))
        interval = next(x.split()[1] for x in test.read_text().splitlines() if x.startswith("evaluation_interval:"))
        config = Path(tmp) / "prom.yml"
        config.write_text(f"global:\n  evaluation_interval: {interval}\nremote_read:\n- url: http://{read}/read\n  read_recent: true\n")
        s1.close()
        s2.close()
        with log.open("w") as stream:
            proc = subprocess.Popen([server, "--config.file=prom.yml", "--web.listen-address="+web],
                                    cwd=tmp, stdout=stream, stderr=subprocess.STDOUT)
            try:
                client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
                for _ in range(150):
                    if proc.poll() is not None:
                        raise RuntimeError("Prometheus exited early")
                    try:
                        with client.open("http://"+web+"/-/ready", timeout=1):
                            break
                    except OSError:
                        time.sleep(.1)
                else:
                    raise TimeoutError("Prometheus readiness")
                result = subprocess.run([driver, "test", "rules", test], cwd=tmp, timeout=3600,
                                        env=dict(os.environ, CAP_WEB=web, CAP_READ=read),
                                        capture_output=True, text=True)
                if proc.poll() is not None:
                    raise RuntimeError("Prometheus exited during evaluation")
                return result.returncode, result.stdout + result.stderr
            finally:
                proc.terminate()
                proc.wait(timeout=30)

"""Run one pair at a time. See README for setup. All output lives below PERF_DIR."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import re
import signal
import shutil
import subprocess as sp
import sys
import time
from urllib.request import urlopen
from urllib.error import HTTPError
from urllib.parse import urlencode

import yaml
import overlap
import workload
from restart import restart

ROOT = Path(__file__).resolve().parents[2]
D = Path(os.environ.get("PERF_DIR", "/tmp/perf1")).resolve()
PLATFORM = "linux/arm64"
PROM = "prom/prometheus:v3.14.0"
VM = "victoriametrics/victoria-metrics:v1.128.0"
ALERT = "victoriametrics/vmalert:v1.128.0"
NET = "perf1-" + str(os.getpid())


def log(*msg):
    print(time.strftime("%FT%T%z"), *msg, flush=True)


def call(*args, **kw):
    sp.run(list(map(str, args)), check=True, **kw)


def fetch(url):
    with urlopen(url, timeout=90) as r:
        return r.read().decode()


def ready(url, name):
    for _ in range(300):
        try:
            fetch(url)
            return
        except OSError:
            time.sleep(1)
    call("docker", "logs", "--tail", "20", name)
    raise RuntimeError(url)


@contextlib.contextmanager
def container(folder, role, image, port, *args, mounts=(), entry=None):
    name = NET+"-"+role
    cmd = ["docker", "run", "--platform", PLATFORM, "--cpus=2", "--memory=5g",
           "--network", NET, "--network-alias", role, "--name", name, "-d"]
    if port:
        cmd += ["-p", f"127.0.0.1::{port}"]
    for mount in mounts:
        cmd += ["-v", mount]
    if entry:
        cmd += ["--entrypoint", entry]
    call(*cmd, image, *args)
    try:
        if port:
            addr = sp.check_output(["docker", "port", name, f"{port}/tcp"], text=True).strip()
            url = "http://"+addr
            ready(url+("/-/ready" if image == PROM else "/metrics"), name)
            yield url
        else:
            yield None
    finally:
        with (folder/(role+".log")).open("a") as out:
            sp.run(["docker", "logs", "--tail", "150", name], stdout=out, stderr=out)
        sp.run(["docker", "rm", "-f", name], check=True)


def render(folder, engine, mode):
    res = "15s" if engine == "prom" else "1m"
    output = sp.check_output(["helm", "template", "kconmon-ng", ROOT/"charts/kconmon-ng",
                              "--show-only", "templates/observability/prometheusrule.yaml",
                              "--set", f"prometheusRule.enabled=true,prometheusRule.resolution={res},topology.mode={mode}"])
    old = (ROOT/"hack/alert-sim/baseline/rules-2.5.2.yaml").read_text()
    for version, data in [("2.5.2", old), ("3.0", output)]:
        path = folder/(version+".yaml")
        groups = yaml.safe_load(data)["spec"]["groups"]
        path.write_text(yaml.safe_dump({"groups": groups}, sort_keys=False))
        call("promtool", "check", "rules", path)


def capacity(extra):
    """Cap all benchmark files at 30 GB and preserve 40 GiB outside them."""
    volume = Path("/System/Volumes/Data")
    if not volume.exists():
        volume = D
    call("df", "-h", volume)
    used = int(sp.check_output(["du", "-sk", D]).split()[0])*1024
    free = shutil.disk_usage(volume).free
    if used+extra >= 30_000_000_000 or free-extra < 40*2**30:
        raise RuntimeError(f"disk guard: {used=} {free=} {extra=}")


def backfill(folder, engine, url=None):
    meta = folder/"history.json"
    cursor = int(time.time())//7200*7200 - 8*86400
    if meta.exists():
        cursor = json.loads(meta.read_text())["end"]
    start = json.loads(meta.read_text())["start"] if meta.exists() else cursor
    while True:
        now = int(time.time())//30*30
        if now-cursor < 30:
            break
        end = min(now, cursor+(86400 if engine == "vm" else 7200-cursor%7200))
        if engine == "prom" and folder.name.split("-")[2] == "full":
            end = min(end, cursor+600)
            capacity(3_800_000_000)
        args = [D/"gen", engine, folder/"series", cursor, end]
        if engine == "vm":
            capacity(3_000_000_000)
            call(*args, url)
        else:
            om = folder/"chunk.om"
            # One aligned two-hour block per file avoids repeated full scans by promtool.
            # The final partial block catches up to the live clock.
            with om.open("wb") as out:
                call(*args, stdout=out)
            call("promtool", "tsdb", "create-blocks-from", "openmetrics", "-q", om, folder/"db",
                 env=dict(os.environ, GOMAXPROCS="2"))
            om.unlink()
        cursor = end
        meta.write_text(json.dumps(dict(start=start, end=end)))
        log("backfill", cursor, "behind", int(time.time())-end)
        if end == now and time.time()-end < 60:
            break


def metrics(url):
    return fetch(url+"/metrics").splitlines()


def gauge(lines, key):
    return next((float(x.split()[-1]) for x in lines if x.startswith(key+" ")), None)


def measure(folder, version, engine, db, api, seconds):
    vm = engine == "vm"
    start = time.monotonic()
    log("measuring", folder.name, version, seconds, api)
    last = {}
    seen = {}
    file = folder/(version+".jsonl")
    with file.open("w") as f:
        def save(**kw):
            print(json.dumps(dict(at=time.time(), load=os.getloadavg(), **kw)), file=f, flush=True)
        save(event="start")
        collision = version == "3.0" and not vm and (folder / "overlap.json").exists()
        observed = dict.fromkeys(overlap.INTERVALS, 0)
        while collision or time.monotonic() - start < seconds:
            lines = metrics(api)
            server = metrics(db) if vm else lines
            rss = gauge(server, "process_resident_memory_bytes")
            alert_rss = gauge(lines, "process_resident_memory_bytes") if vm else 0
            save(rss=rss, alert_rss=alert_rss, cpu_seconds=gauge(server, "process_cpu_seconds_total"),
                 series=gauge(server, "prometheus_tsdb_head_series"))
            if vm:
                readings = {}
                for line in lines:
                    if line.startswith("vmalert_iteration_duration_seconds_"):
                        key, val = line.rsplit(" ", 1)
                        group = re.search(r'group="([^"]+)"', key)[1]
                        readings.setdefault(group, {})[key.split("{")[0].split("_")[-1]] = float(val)
                for group, values in readings.items():
                    count, total = values["count"], values["sum"]
                    pc, pt = last.get(group, (0, 0))
                    if count > pc:
                        save(group=group, duration=total-pt, iterations=count-pc)
                    last[group] = count, total
            groups = json.loads(fetch(api+"/api/v1/rules"))["data"]["groups"]
            for g in groups:
                name = g["name"]
                if not vm and g["lastEvaluation"] != last.get(name) and g["evaluationTime"]:
                    last[name] = g["lastEvaluation"]
                    if collision:
                        observed[name] += 1
                    save(group=name, duration=g["evaluationTime"], iterations=1, evaluated=g["lastEvaluation"])
                for i, rule in enumerate(g["rules"]):
                    k = (name, i)
                    stamp = rule.get("lastEvaluation")
                    if stamp != seen.get(k) and rule.get("evaluationTime"):
                        seen[k] = stamp
                        save(parent=name, rule=rule["name"], duration=rule["evaluationTime"],
                             error=rule.get("lastError") or "", state=rule.get("state"))
            elapsed = time.monotonic() - start
            if not collision:
                time.sleep(4)
            elif elapsed >= seconds:
                # The iteration counter increments at start, /rules updates on completion.
                # Retain every observation and allow a bounded final poll across that gap.
                if overlap.settled(lines, observed):
                    break
                if elapsed >= seconds + 10:
                    raise RuntimeError("no consistent final rule snapshot")
                time.sleep(.25)
            else:
                time.sleep(min(4, seconds - elapsed))
        save(event="end", elapsed=time.monotonic()-start)
        queries = [("active", 'count({__name__!=""})'), ("raw", 'count({__name__=~"kconmon_ng_.*"})'),
                            ("loss", 'max(kconmon_ng_udp_packet_loss_ratio)'),
                            ("slow", 'count(kconmon:pair_loss:ratio_24h)')]
        if collision:
            queries.append(("live", 'min_over_time(up{job="workload"}[20m]) == 1 '
                                    'and count_over_time(up{job="workload"}[20m]) >= 80'))
        for label, expr in queries:
            def query(q):
                return json.loads(fetch(db+"/api/v1/query?"+urlencode({"query": q})))["data"]["result"]

            try:
                if vm and "-150-full" in folder.name and label in ("active", "raw"):
                    # Broad count selectors can exceed VM's sample cap on the full mesh.
                    # Disjoint prefixes keep the diagnostic below it without changing rule limits.
                    total = 0
                    stamp = int(time.time())
                    prefixes = ["[a-d]", "[e-i]", "[j-o]", "p", "[q-t]", "u", "[v-z]"]
                    selectors = ['{__name__=~"kconmon_ng_'+prefix+'.*"}' for prefix in prefixes]
                    if label == "active":
                        selectors.append('{__name__!="",__name__!~"kconmon_ng_.*"}')
                    for selector in selectors:
                        parts = query(f"count({selector})")
                        if parts:
                            total += int(parts[0]["value"][1])
                    values = [{"value": [stamp, str(total)]}]
                else:
                    values = query(expr)
                save(query=label, result=values)
            except HTTPError as exc:
                save(query=label, result=[], diagnostic_error=exc.read().decode())
        (folder/(version+".metrics")).write_text("\n".join(lines))
    log("finished", folder.name, version)


def execute(engine, n, mode, label, seconds, *, collide=False, gogc=None):
    if gogc is not None and (not collide or gogc <= 0):
        raise ValueError("--prom-gogc requires --overlap and a positive integer")
    if collide and ((engine, n, mode) != ("prom", 125, "sparse") or seconds < 1200 or not label):
        raise ValueError("--overlap requires prom 125 sparse, a fresh --label and at least 1200 seconds")
    if not re.fullmatch(r"(?:-[-a-zA-Z0-9_]+)?", label):
        raise ValueError("use a simple suffix such as -quiet")
    folder = D/f"{engine}-{n}-{mode}{label}"
    if mode == "full" and engine == "prom" and not (folder/"history.json").exists():
        raise RuntimeError("Pre-stage full Prometheus history with prepare.py within the disk cap")
    capacity(4_000_000_000 if mode == "sparse" or engine == "prom" else 26_000_000_000)
    folder.mkdir(exist_ok=True)
    if (folder/"db").exists() and not (folder/"history.json").exists():
        raise FileExistsError(f"Unmanaged or partial database at {folder}")
    if any(folder.glob("*.jsonl")):
        raise FileExistsError(f"Use a fresh --label to preserve {folder}")
    if collide:
        (folder / "overlap.json").write_text(json.dumps({"gogc": gogc if gogc is not None else 75}))
    render(folder, engine, mode)
    edges = workload.generate(n, mode, folder/"series")
    log(folder, "edges", edges)
    (folder/"db").mkdir(mode=0o777, exist_ok=True)
    (folder/"db").chmod(0o777)
    vm = engine == "vm"
    scrape = dict(job_name="workload", honor_labels=True, scrape_interval="60s" if vm else "15s",
                  static_configs=[dict(targets=["source:9300"])])
    config = folder/"scrape.yml"
    config.write_text(yaml.safe_dump(dict(scrape_configs=[scrape])))
    if not vm:
        backfill(folder, engine)
    call("docker", "network", "create", NET)
    mounts = [f"{folder}:/cfg:ro", f"{folder}/db:/data"]
    try:
        with contextlib.ExitStack() as stack:
            stack.enter_context(container(folder, "source", PROM, None, "live", "/cfg/series",
                                          mounts=[f"{D}/live:/live:ro", f"{folder}:/cfg:ro"], entry="/live"))
            if vm:
                db = stack.enter_context(container(folder, "db", VM, 8428, "-storageDataPath=/data",
                      "-dedup.minScrapeInterval=60s", "-promscrape.config=/cfg/scrape.yml",
                      "-memory.allowedBytes=2GiB", "-search.disableCache",
                      "-promscrape.maxScrapeSize=128MiB", mounts=mounts))
                backfill(folder, engine, db)
                time.sleep(35)
                status = metrics(db)
                (folder/"import.metrics").write_text("\n".join(status))
                if any(line.startswith('vm_rows_invalid_total{type="vmimport"}') and
                       float(line.split()[-1]) for line in status):
                    raise RuntimeError("invalid VM import rows")
            for version in ("2.5.2", "3.0"):
                with contextlib.ExitStack() as phase:
                    if vm:
                        api = phase.enter_context(container(folder, "alert", ALERT, 8880,
                              "-datasource.url=http://db:8428", "-remoteWrite.url=http://db:8428",
                              "-notifier.blackhole", "-evaluationInterval=30s", "-rule.evalDelay=30s",
                              "-rule=/cfg/"+version+".yaml", mounts=[mounts[0]]))
                    else:
                        rule_path = "/cfg/" + version + ".yaml"
                        settings = {"global": {"evaluation_interval": "30s"}, "scrape_configs": [scrape]}
                        if collide and version == "3.0":
                            rule_path = overlap.RULE_FILE
                            shutil.copyfile(folder / "3.0.yaml", folder / Path(rule_path).name)
                            if gogc is not None:
                                settings["runtime"] = {"gogc": gogc}
                        settings["rule_files"] = [rule_path]
                        config.write_text(yaml.safe_dump(settings))
                        api = db = phase.enter_context(container(folder, "db", PROM, 9090,
                                   "--config.file=/cfg/scrape.yml", "--storage.tsdb.path=/data", mounts=mounts))
                    measure(folder, version, engine, db, api, seconds)
                    if version == "3.0" and n == 125 and mode == "sparse" and not label:
                        restart(folder, vm, NET+("-alert" if vm else "-db"), metrics, fetch, gauge)
    finally:
        call("docker", "network", "rm", NET)
    shutil.rmtree(folder/"db")
    (folder/"series").unlink()
    if collide:
        overlap.verify(folder, gogc if gogc is not None else 75)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    parser = argparse.ArgumentParser()
    parser.add_argument("engine", choices=["vm", "prom"])
    parser.add_argument("nodes", type=int)
    parser.add_argument("mode", choices=["sparse", "full"])
    parser.add_argument("--label", default="")
    parser.add_argument("--seconds", type=int, default=1210)
    parser.add_argument("--overlap", action="store_true", help="exercise coincident records and slow groups")
    parser.add_argument("--prom-gogc", type=int, help="override runtime.gogc only for the 3.0 overlap stress run")
    args = parser.parse_args()
    execute(args.engine, args.nodes, args.mode, args.label, args.seconds,
            collide=args.overlap, gogc=args.prom_gogc)

"""Sample fresh rule evaluations after restarting just one benchmark container."""
import json
import os
import subprocess as sp
import time
from urllib.error import URLError


def restart(folder, vm, name, read, fetch, gauge):
    port = 8880 if vm else 9090
    start = time.monotonic()
    report = dict(at=time.time(), load=os.getloadavg(), group={}, samples=[])
    sp.run(["docker", "restart", "-t", "20", name], check=True)
    report["restart"] = time.monotonic()-start
    addr = sp.check_output(["docker", "port", name, f"{port}/tcp"], text=True).strip()
    api = "http://"+addr
    until = start+365
    while time.monotonic() < until:
        try:
            lines = read(api)
            rss = gauge(lines, "process_resident_memory_bytes")
            report["samples"].append([time.monotonic()-start, rss, os.getloadavg()[0]])
            groups = json.loads(fetch(api+"/api/v1/rules"))["data"]["groups"]
            for group in groups:
                if group["rules"] and all(r.get("evaluationTime") and not r.get("lastError") for r in group["rules"]):
                    report["group"].setdefault(group["name"], time.monotonic()-start)
            if len(report["group"]) == sum(1 for g in groups if g["rules"]):
                until = min(until, time.monotonic()+10)
        except (URLError, ConnectionError, TimeoutError, ValueError):
            pass
        time.sleep(.4)
    report["elapsed"] = time.monotonic()-start
    (folder/"restart.json").write_text(json.dumps(report))
    print("restart", report["group"], flush=True)

"""Optionally pre-stage Prometheus history outside Docker before running the live campaign."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
import shutil
import time

from run import D, backfill, call, capacity, log, workload


def prepare(n, mode, workers):
    folder = D/f"prom-{n}-{mode}"
    capacity(4_000_000_000)
    if mode == "full" and n >= 150:
        raise RuntimeError("N=150 full Prometheus staging exceeds the 30 GB budget")
    folder.mkdir(exist_ok=True)
    if list(folder.glob("*.jsonl")):
        raise RuntimeError("already measured")
    db = folder/"db"
    db.mkdir(exist_ok=True)
    if not (folder/"series").exists():
        workload.generate(n, mode, folder/"series")
    if mode != "full":
        backfill(folder, "prom")
        return
    # Use disjoint intervals and separate promtool output directories. Only move
    # complete blocks. The manifest advances after checking all block boundaries.
    meta = folder/"history.json"
    end = int(time.time())//7200*7200
    start = json.loads(meta.read_text())["start"] if meta.exists() else end-8*86400
    existing = {}
    for file in db.glob("*/meta.json"):
        data = json.loads(file.read_text())
        existing[data["minTime"]//1000] = (data["maxTime"]-1)//1000+15
    if existing:
        start = min(existing)
    cursor = start
    todo = []
    while cursor < end:
        if cursor in existing:
            cursor = existing[cursor]
        else:
            span = min(1800, 7200-cursor%7200)
            todo.append((cursor, span))
            cursor += span

    def segment(bounds):
        t, span = bounds
        scratch = folder/f"staging-{t}"
        scratch.mkdir(exist_ok=True)
        chunk = scratch/"samples.om"
        with chunk.open("wb") as out:
            call(D/"gen", "prom", folder/"series", t, t+span, stdout=out)
        call("promtool", "tsdb", "create-blocks-from", "openmetrics", "-q", chunk, scratch/"blocks",
             env=dict(os.environ, GOMAXPROCS="2"))
        chunk.unlink()
        for file in (scratch/"blocks").glob("*/meta.json"):
            file.parent.rename(db/file.parent.name)
        shutil.rmtree(scratch)
        log("finished", t, "of", end)

    # Close out the final blocks serially to stay below the cap.
    while todo:
        try:
            capacity(workers * 7_000_000_000)
        except RuntimeError:
            if workers == 1:
                raise
            workers -= 1
            continue
        with ThreadPoolExecutor(workers) as pool:
            list(pool.map(segment, todo[:workers]))
        todo = todo[workers:]
    cursor = start
    for block in sorted((json.loads(f.read_text()) for f in db.glob("*/meta.json")), key=lambda m: m["minTime"]):
        assert block["minTime"] == cursor*1000
        cursor = (block["maxTime"]-1)//1000+15
    assert cursor == end
    meta.write_text(json.dumps(dict(start=start, end=end)))


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    p.add_argument("n", type=int)
    p.add_argument("mode", choices=["full", "sparse"])
    p.add_argument("--workers", type=int, default=1)
    args = p.parse_args()
    prepare(args.n, args.mode, args.workers)

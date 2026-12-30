"""Tests for backtest.py against a recorded history (no cluster).

Run: python3 hack/alerts-backtest/test_backtest.py  (stdlib unittest + PyYAML). testdata/history.json holds
query_range response bodies in the Prometheus API format, one per query, on a 30s grid from 2026-10-20 10:00 to
10:20 UTC; Prometheus itself has no data from 10:06 to 10:07. The gap-mask query is also checked in promtool and
vmalert-tool ($VMALERT_TOOL or PATH) when they are installed.
"""
import contextlib
import copy
import http.server
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import unittest
import urllib.parse
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import backtest  # noqa: E402

DATA = os.path.join(HERE, "testdata")
OLD = os.path.join(DATA, "rules-old.yaml")
NEW = os.path.join(DATA, "rules-new.yaml")
BASELINE_252 = os.path.join(HERE, "..", "alert-sim", "baseline", "rules-2.5.2.yaml")

with open(os.path.join(DATA, "history.json")) as fh:
    HISTORY = json.load(fh)
T0, END, STEP = HISTORY["start"], HISTORY["end"], HISTORY["step"]
WINDOW = ["--start", "2026-10-20T10:00", "--end", "2026-10-20T10:20", "--step", "30s"]


def m(minutes):
    return T0 + int(minutes * 60)


def trimmed(body, start, end):
    """A recorded body cut to [start, end], as Prometheus answers a query over that range."""
    out = []
    for s in body["data"]["result"]:
        vals = [v for v in s["values"] if start <= float(v[0]) <= end]
        if vals:
            out.append({"metric": s["metric"], "values": vals})
    return {"status": "success", "data": {"resultType": "matrix", "result": out}}


class Recorded:
    """fetch() replaying history.json; fails on any query it has no recording for."""

    def __init__(self, history=HISTORY):
        self.history = history
        self.calls = []

    def __call__(self, expr, start, end, step):
        self.calls.append((expr, start, end, step))
        if step != self.history["step"]:
            raise AssertionError(f"step {step}, recorded at {self.history['step']}")
        body = self.history["responses"].get(expr)
        if body is None:
            raise AssertionError(f"no recorded response for {expr!r}")
        return backtest.parse_response(json.dumps(trimmed(body, start, end)))


def spans(episodes, alert):
    return sorted((e["start"], e["end"]) for e in episodes if e["alert"] == alert)


def run_main(argv):
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        try:
            rc = backtest.main(argv)
        except SystemExit as e:
            rc = e.code
    return rc, out.getvalue(), err.getvalue()


def replay_file(path, alive, fetch=None):
    alerts, _ = backtest.load_rules(path)
    eps, errors = backtest.replay(alerts, fetch or Recorded(), T0, END, STEP, alive)
    if errors:
        raise AssertionError(errors)
    return eps


def recorded_alive():
    return backtest.alive_steps(Recorded(), T0, END, STEP, 90)


class Durations(unittest.TestCase):
    def test_parse(self):
        cases = {"5m": 300, "1h30m": 5400, "30s": 30, "2d": 172800, "1w": 604800, "500ms": 0.5,
                 "60": 60, 45: 45, "": 0, None: 0}
        for raw, want in cases.items():
            self.assertEqual(backtest.parse_duration(raw), want, raw)

    def test_rejects_garbage(self):
        for raw in ("5 minutes", "m5", "1.5m", "5mm"):
            with self.assertRaises(ValueError, msg=raw):
                backtest.parse_duration(raw)


class LoadRules(unittest.TestCase):
    def test_rendered_chart_documents(self):
        alerts, records = backtest.load_rules(OLD)
        self.assertEqual([a["alert"] for a in alerts], ["GapHeld", "GapBroken", "ShortBlip", "ShortHeld"])
        self.assertEqual(records, {"backtest:gap_held:bool"})

    def test_rules_file(self):
        alerts, records = backtest.load_rules(NEW)
        self.assertEqual([a["alert"] for a in alerts], ["GapHeld", "GapBroken", "ShortHeld", "NewOnly"])
        self.assertEqual(records, set())

    def test_released_252_rules(self):
        alerts, _ = backtest.load_rules(BASELINE_252)
        self.assertEqual(len(alerts), 14)


class Replay(unittest.TestCase):
    def test_alive_steps_skip_the_prometheus_gap(self):
        alive = recorded_alive()
        self.assertEqual(len(alive), 38)
        self.assertFalse({m(6), m(6.5), m(7)} & alive)

    def test_gap_breaks_for(self):
        eps = replay_file(OLD, recorded_alive())
        # 7 minutes true across the gap, never 3 minutes on one side of it.
        self.assertEqual(spans(eps, "GapBroken"), [])
        self.assertEqual(spans(eps, "GapHeld"), [(m(2), m(5.5)), (m(9.5), m(20))])

    def test_without_the_gap_the_same_series_fire(self):
        # Control for the test above: the recorded series do hold `for` when Prometheus has no gap.
        eps = replay_file(OLD, set(range(T0, END + 1, STEP)))
        self.assertEqual(spans(eps, "GapBroken"), [(m(6), m(10))])
        self.assertEqual(spans(eps, "GapHeld"), [(m(2), m(20))])

    def test_short_firing_at_30s_step(self):
        eps = replay_file(OLD, recorded_alive())
        self.assertEqual(spans(eps, "ShortBlip"), [(m(12), m(12))])
        # true at 15m and 15m30 holds `for: 30s`; the lone sample at 18m does not.
        self.assertEqual(spans(eps, "ShortHeld"), [(m(15.5), m(15.5))])
        blip = [e for e in eps if e["alert"] == "ShortBlip"][0]
        self.assertEqual(blip["labels"], {"node": "node-3", "pod": "agent-x"})
        self.assertEqual(blip["minutes"], 1)

    def test_chunked_queries_cover_every_step_once(self):
        whole = replay_file(OLD, recorded_alive())
        fetch = Recorded()
        with mock.patch.object(backtest, "MAX_POINTS", 4):
            alive = backtest.alive_steps(fetch, T0, END, STEP, 90)
            chunked = replay_file(OLD, alive, fetch)
        self.assertEqual(chunked, whole)
        windows = [(s, e) for q, s, e, _ in fetch.calls if q == "gap_held > 0"]
        self.assertGreater(len(windows), 5)
        covered = [t for s, e in windows for t in range(s, e + 1, STEP)]
        self.assertEqual(covered, list(range(T0, END + 1, STEP)))


class Compare(unittest.TestCase):
    def test_episodes_only_in_one_set(self):
        alive = recorded_alive()
        only_old, only_new = backtest.compare(replay_file(OLD, alive), replay_file(NEW, alive), STEP)
        self.assertEqual([(e["alert"], e["start"]) for e in only_old], [("ShortBlip", m(12))])
        self.assertEqual([(e["alert"], e["start"]) for e in only_new],
                         [("NewOnly", m(2)), ("GapBroken", m(5)), ("GapBroken", m(9.5))])

    def test_match_needs_same_scope_labels(self):
        ep = {"alert": "A", "start": 0, "end": 60, "minutes": 2, "labels": {"node": "n1", "pod": "p1"}}
        same = dict(ep, labels={"node": "n1", "pod": "p2"}, start=30)
        other = dict(ep, labels={"node": "n2"})
        later = dict(ep, start=600, end=660)
        self.assertEqual(backtest.compare([ep], [same], 30), ([], []))
        self.assertEqual(backtest.compare([ep], [other], 30), ([ep], [other]))
        self.assertEqual(backtest.compare([ep], [later], 30), ([ep], [later]))


class FakePrometheus(http.server.BaseHTTPRequestHandler):
    """Prometheus HTTP API under a path prefix, answering from a history like history.json."""
    prefix = "/select/0/prometheus"
    history = HISTORY
    methods = []

    def _answer(self, params):
        expr = params["query"][0]
        start, end, step = (float(params[k][0]) for k in ("start", "end", "step"))
        body = self.history["responses"].get(expr)
        if body is None or step != self.history["step"]:
            code, out = 400, {"status": "error", "errorType": "bad_data", "error": f"unrecorded {expr}"}
        else:
            code, out = 200, trimmed(body, start, end)
        raw = json.dumps(out).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_POST(self):
        if self.path != self.prefix + "/api/v1/query_range":
            self.send_error(404)
            return
        self.methods.append("POST")
        length = int(self.headers["Content-Length"])
        self._answer(urllib.parse.parse_qs(self.rfile.read(length).decode()))

    def do_GET(self):
        url = urllib.parse.urlsplit(self.path)
        if url.path != self.prefix + "/api/v1/query_range":
            self.send_error(404)
            return
        self.methods.append("GET")
        self._answer(urllib.parse.parse_qs(url.query))

    def log_message(self, *args):
        pass


class Cli(unittest.TestCase):
    def serve(self, history=HISTORY):
        handler = type("Handler", (FakePrometheus,), {"history": history, "methods": []})
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        self.handler = handler
        return f"http://127.0.0.1:{srv.server_port}{FakePrometheus.prefix}/"

    def test_prom_url_text_report(self):
        rc, out, err = run_main(["--rules", OLD, "--prom-url", self.serve()] + WINDOW)
        self.assertEqual(rc, 0, err)
        self.assertIn("prometheus had data at 38 of 41 steps", err)
        lines = out.splitlines()
        self.assertEqual(lines[0], "window 10-20 10:00 .. 10-20 10:20 UTC, step 30s, 4 rules, 4 episodes: "
                                   "GapHeld=2 ShortBlip=1 ShortHeld=1")
        self.assertEqual(lines[1:], [
            "  10-20 10:02 ~4m GapHeld source_node=node-a destination_node=node-b",
            "  10-20 10:09 ~11m GapHeld source_node=node-a destination_node=node-b",
            "  10-20 10:12 ~1m ShortBlip node=node-3",
            "  10-20 10:15 ~1m ShortHeld node=node-4",
        ])
        # POST: rendered 3.0 expressions outgrow what a GET URL carries safely.
        self.assertEqual(set(self.handler.methods), {"POST"})

    def test_prom_url_json(self):
        rc, out, err = run_main(["--rules", OLD, "--prom-url", self.serve(), "--json", "--only", "^Short"] + WINDOW)
        self.assertEqual(rc, 0, err)
        got = json.loads(out)
        self.assertEqual([(e["alert"], e["start"], e["end"]) for e in got],
                         [("ShortBlip", m(12), m(12)), ("ShortHeld", m(15.5), m(15.5))])

    def test_compare_report(self):
        rc, out, err = run_main(["--compare", OLD, NEW, "--prom-url", self.serve()] + WINDOW)
        self.assertEqual(rc, 0, err)
        self.assertEqual(out.splitlines(), [
            "window 10-20 10:00 .. 10-20 10:20 UTC, step 30s",
            f"old {OLD}: 4 rules, 4 episodes",
            f"new {NEW}: 4 rules, 6 episodes",
            "only in old (1):",
            "  10-20 10:12 ~1m ShortBlip node=node-3",
            "only in new (3):",
            "  10-20 10:02 ~1m NewOnly node=node-5",
            "  10-20 10:05 ~1m GapBroken source_node=node-c destination_node=node-d",
            "  10-20 10:09 ~1m GapBroken source_node=node-c destination_node=node-d",
        ])

    def test_compare_json(self):
        rc, out, err = run_main(["--compare", OLD, NEW, "--prom-url", self.serve(), "--json"] + WINDOW)
        self.assertEqual(rc, 0, err)
        got = json.loads(out)
        self.assertEqual([e["alert"] for e in got["only_old"]], ["ShortBlip"])
        self.assertEqual([e["alert"] for e in got["only_new"]], ["NewOnly", "GapBroken", "GapBroken"])

    def test_a_rule_that_fails_to_evaluate_fails_the_run(self):
        with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as fh:
            fh.write("groups:\n- name: g\n  rules:\n"
                     "  - {alert: Unrecorded, expr: 'nothing_recorded > 0'}\n"
                     "  - {alert: ShortBlip, expr: 'short_blip > 0'}\n")
        self.addCleanup(os.unlink, fh.name)
        rc, out, err = run_main(["--rules", fh.name, "--prom-url", self.serve()] + WINDOW)
        self.assertEqual(rc, 1)
        self.assertIn("!! Unrecorded: ", err)
        self.assertIn("unrecorded nothing_recorded > 0", err)
        self.assertIn("ShortBlip node=node-3", out)

    def test_no_prometheus_data_fails_the_run(self):
        history = copy.deepcopy(HISTORY)
        history["responses"][backtest.alive_query(90)]["data"]["result"] = []
        rc, out, err = run_main(["--rules", OLD, "--prom-url", self.serve(history)] + WINDOW)
        self.assertEqual(rc, 1)
        self.assertIn("no data", err)
        self.assertEqual(out, "")

    def test_alive_selector_narrows_the_gap_mask(self):
        # A shared VictoriaMetrics answers `up` for every cluster it stores: another cluster's scrapes
        # would hide this one's gaps, so the mask must read only the selected series.
        sel = 'up{cluster="a"}'
        history = copy.deepcopy(HISTORY)
        history["responses"][backtest.alive_query(90, sel)] = history["responses"].pop(backtest.alive_query(90))
        rc, out, err = run_main(["--rules", OLD, "--prom-url", self.serve(history), "--alive-selector", sel]
                                + WINDOW)
        self.assertEqual(rc, 0, err)
        self.assertIn("prometheus had data at 38 of 41 steps", err)
        self.assertEqual(backtest.alive_query(90, sel),
                         'count(up{cluster="a"}) and on() (time() - max(timestamp(up{cluster="a"})) <= 90)')

    def test_notes_on_what_is_not_replayed(self):
        with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as fh:
            fh.write("groups:\n- name: g\n  rules:\n"
                     "  - {record: 'backtest:short:bool', expr: 'short_blip > 0'}\n"
                     "  - {alert: ShortBlip, expr: 'max_over_time(backtest:short:bool[1m:30s]) > 0',"
                     " keep_firing_for: 5m}\n")
        self.addCleanup(os.unlink, fh.name)
        with mock.patch.dict(HISTORY["responses"], {
                "max_over_time(backtest:short:bool[1m:30s]) > 0": HISTORY["responses"]["short_blip > 0"]}):
            rc, _, err = run_main(["--rules", fh.name, "--prom-url", self.serve()] + WINDOW)
        self.assertEqual(rc, 0, err)
        self.assertIn("ShortBlip reads recording rules (backtest:short:bool)", err)
        self.assertIn("ShortBlip has keep_firing_for: not emulated", err)

    def test_a_file_without_alert_rules_is_an_error(self):
        # Compared against an empty set, every episode of the other would read as only on its side.
        with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as fh:
            fh.write("groups:\n- name: g\n  rules:\n  - {record: 'backtest:x', expr: 'short_blip > 0'}\n")
        self.addCleanup(os.unlink, fh.name)
        for argv in (["--rules", fh.name], ["--compare", OLD, fh.name], ["--compare", fh.name, NEW]):
            with self.subTest(argv):
                rc, out, err = run_main(argv + ["--prom-url", self.serve()] + WINDOW)
                self.assertEqual(rc, 2)
                self.assertIn(f"no alert rules in {fh.name}", err)
                self.assertEqual(out, "")
                self.assertEqual(self.handler.methods, [], "queried Prometheus before checking the rules")

    def test_only_matching_nothing_is_not_an_error(self):
        rc, out, err = run_main(["--rules", OLD, "--only", "^NoSuchAlert$", "--prom-url", self.serve()] + WINDOW)
        self.assertEqual(rc, 0, err)
        self.assertEqual(out.splitlines(), ["window 10-20 10:00 .. 10-20 10:20 UTC, step 30s, 0 rules, 0 episodes"])

    def test_source_options(self):
        cases = [
            ["--rules", OLD] + WINDOW,
            ["--rules", OLD, "--prom-url", "http://x", "--ctx", "c", "--svc", "ns/svc:9090"] + WINDOW,
            ["--rules", OLD, "--svc", "ns/svc:9090"] + WINDOW,
            ["--rules", OLD, "--ctx", "c", "--svc", "svc:9090"] + WINDOW,
            ["--rules", OLD, "--compare", OLD, NEW, "--prom-url", "http://x"] + WINDOW,
        ]
        for argv in cases:
            rc, _, err = run_main(argv)
            self.assertEqual(rc, 2, argv)
            self.assertIn("error:", err)


class Kubectl(unittest.TestCase):
    def test_service_proxy_path(self):
        body = json.dumps(trimmed(HISTORY["responses"]["short_blip > 0"], T0, END))
        done = subprocess.CompletedProcess([], 0, stdout=body, stderr="")
        with mock.patch.object(backtest.subprocess, "run", return_value=done) as run:
            got = backtest.kubectl_fetch("prod", "monitoring/prometheus-operated:9090")(
                "short_blip > 0", T0, END, STEP)
        argv = run.call_args.args[0]
        self.assertEqual(argv[:5], ["kubectl", "--context", "prod", "get", "--raw"])
        path, _, query = argv[5].partition("?")
        self.assertEqual(path, "/api/v1/namespaces/monitoring/services/prometheus-operated:9090"
                               "/proxy/api/v1/query_range")
        self.assertEqual(urllib.parse.parse_qs(query), {
            "query": ["short_blip > 0"], "start": [str(T0)], "end": [str(END)], "step": [str(STEP)]})
        self.assertEqual(got[0]["metric"], {"node": "node-3", "pod": "agent-x"})

    def test_kubectl_failure(self):
        failed = subprocess.CompletedProcess([], 1, stdout="", stderr="Error from server (Forbidden): nope")
        with mock.patch.object(backtest.subprocess, "run", return_value=failed):
            with self.assertRaisesRegex(RuntimeError, "Forbidden"):
                backtest.kubectl_fetch("c", "ns/svc:9090")("up", T0, END, STEP)


class ParseResponse(unittest.TestCase):
    def test_errors(self):
        for text, want in [
            ('{"status": "error", "errorType": "bad_data", "error": "parse error"}', "parse error"),
            ("<html>bad gateway</html>", "not JSON"),
            ('{"status": "success", "data": {"resultType": "vector", "result": []}}', "vector"),
        ]:
            with self.assertRaisesRegex(RuntimeError, want):
                backtest.parse_response(text)


VMALERT_TOOL = os.environ.get("VMALERT_TOOL") or shutil.which("vmalert-tool")


class GapMaskInEngines(unittest.TestCase):
    """The mask query on a 90s scrape gap: count(up) alone still answers from the lookback window."""

    def write(self, d, section, with_control):
        mask = backtest.alive_query(60)
        cases = [(mask, "2m", True), (mask, "3m30s", False), (mask, "4m30s", True)]
        if with_control:
            cases.append(("count(up)", "3m30s", True))
        tests = [{"expr": q, "eval_time": t, "exp_samples": [{"labels": "{}", "value": 1}] if hit else []}
                 for q, t, hit in cases]
        with open(os.path.join(d, "rules.yaml"), "w") as fh:
            fh.write("groups:\n- name: unused\n  rules:\n  - {record: unused, expr: vector(1)}\n")
        path = os.path.join(d, "test.yaml")
        with open(path, "w") as fh:
            json.dump({"rule_files": ["rules.yaml"], "evaluation_interval": "30s", "tests": [{
                "interval": "30s",
                # samples 0s..2m, none 2m30s..4m, again from 4m30s
                "input_series": [{"series": 'up{job="a"}', "values": "1x4 _x4 1x4"}],
                section: tests}]}, fh)
        return path

    @unittest.skipUnless(shutil.which("promtool"), "promtool not on PATH")
    def test_promtool(self):
        with tempfile.TemporaryDirectory() as d:
            out = subprocess.run(["promtool", "test", "rules", self.write(d, "promql_expr_test", True)],
                                 capture_output=True, text=True, cwd=d)
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)

    @unittest.skipUnless(VMALERT_TOOL, "vmalert-tool not found")
    def test_vmalert_tool(self):
        with tempfile.TemporaryDirectory() as d:
            out = subprocess.run([VMALERT_TOOL, "unittest", "--files", self.write(d, "metricsql_expr_test", False)],
                                 capture_output=True, text=True, cwd=d)
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)


if __name__ == "__main__":
    unittest.main()

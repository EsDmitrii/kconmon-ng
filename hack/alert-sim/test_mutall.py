"""Run with python hack/alert-sim/test_mutall.py."""
import contextlib
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import mutall
from mutall import gate


class ReviewNotes(unittest.TestCase):
    def test_linked_checkout_uses_shared_notes_unless_it_has_its_own(self):
        with tempfile.TemporaryDirectory() as tmp:
            main, linked = Path(tmp) / "main", Path(tmp) / "linked"
            linked.mkdir()
            local = linked / gate.SDD_RELATIVE
            with patch.object(gate, "ROOT", str(linked)), patch.object(
                subprocess, "check_output", return_value=str(main / ".git") + "\n"
            ) as git:
                self.assertEqual(Path(gate.default_sdd()), local)
                git.assert_not_called()
                (linked / ".git").touch()
                self.assertEqual(Path(gate.default_sdd()), main / gate.SDD_RELATIVE)
                local.mkdir(parents=True)
                self.assertEqual(Path(gate.default_sdd()), local)
                git.assert_called_once()


class ReleaseManifests(unittest.TestCase):
    def test_mutations_still_match_the_chart(self):
        chart = Path(gate.CHART).resolve()
        for task, _, mutant in mutall.jobs([]):
            with self.subTest(task=task, mutant=mutant["id"]):
                path = (Path(gate.ROOT) / mutant["file"]).resolve()
                self.assertTrue(path.is_relative_to(chart), mutant["file"])
                self.assertEqual(path.read_text().count(mutant["old"]), 1, mutant["file"])


class Mutall(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.chart = self.root / "charts/kconmon-ng"
        self.chart.mkdir(parents=True)
        self.rule = self.chart / "rule"
        self.rule.write_text("before old after")
        patches = patch.multiple(gate, ROOT=str(self.root), CHART=str(self.chart))
        patches.start()
        self.addCleanup(patches.stop)
        self.m = dict(id="m", cell="node/test.yaml", file="charts/kconmon-ng/rule", old="old", new="new")

    def test_exactly_one_replacement_in_private_chart(self):
        path, error = gate.apply_mutant(self.m, self.root)
        self.assertIsNone(error)
        self.assertEqual((Path(path) / "rule").read_text(), "before new after")
        self.assertEqual(self.rule.read_text(), "before old after")
        for old, count in (("absent", 0), ("e", 3)):
            path, error = gate.apply_mutant(dict(self.m, old=old), self.root)
            self.assertIsNone(path)
            self.assertIn(f"occurs {count} times", error)

    def test_shards_partition_even_a_single_manifest(self):
        items = list(range(8))
        parts = [items[mutall.shard(f"{k}/3")] for k in range(1, 4)]
        self.assertEqual(parts, [[0, 3, 6], [1, 4, 7], [2, 5]])
        for bad in ("0/2", "3/2", "1/0", "1", "x/y"):
            with self.assertRaises(mutall.argparse.ArgumentTypeError):
                mutall.shard(bad)

    def test_empty_shard_cannot_pass(self):
        manifest = self.root / "task.yaml"
        manifest.write_text(json.dumps(dict(mutants=[self.m])))
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as exc:
            mutall.main(["--manifests", str(manifest), "--shard", "2/2"])
        self.assertNotEqual(exc.exception.code, 0)

    def test_release_manifests_request_both_engines(self):
        selected = list(mutall.jobs([]))
        self.assertTrue(selected)
        for task, engines, mutant in selected:
            self.assertCountEqual(engines, ("prometheus", "vmalert"), (task, mutant["id"]))

    def test_report_and_exit_code(self):
        manifest = self.root / "task.yaml"
        mutants = [dict(self.m, id=name) for name in ("red", "green", "bad-head")]
        mutants[2]["cell"] = "bad-head.yaml"
        manifest.write_text(json.dumps(dict(engines=["vmalert"], mutants=mutants)))

        def run(runner, specs, chart, tag):
            self.assertEqual((runner.jobs, runner.engines), (1, "vmalert"))
            state = "FAIL" if tag == "mut-red" else "PASS"
            if "bad-head" in specs[0]:
                state = "ERROR"
            return {specs[0]: {"vmalert": (state, "")}}, subprocess.CompletedProcess([], 0, "", "")

        out = self.root / "out"
        with patch.object(gate.Gate, "run_specs", run), contextlib.redirect_stdout(io.StringIO()) as stdout:
            rc = mutall.main(["--manifests", str(manifest), "-j", "2", "--out", str(out)])
        self.assertEqual(rc, 1)
        self.assertEqual(stdout.getvalue(), (out / "mutall.txt").read_text())
        self.assertIn("task/red killed node/test.yaml vmalert=FAIL", stdout.getvalue())
        self.assertIn("killed=1 survived=1 error=1", stdout.getvalue())
        rows = json.loads((out / "mutall.json").read_text())
        self.assertEqual([r["status"] for r in rows], ["killed", "survived", "error"])
        self.assertIn("not green", rows[-1]["detail"])

    def test_render_refusal_requires_the_diagnostic(self):
        job = ("task", ["prometheus"], dict(self.m, render_refusal="bad threshold"))
        for message, verdict in (("bad threshold", "killed"), ("other", "error")):
            spec = str(mutall.HERE / "scenarios" / self.m["cell"])
            head = ({spec: {"prometheus": ("PASS", "")}}, subprocess.CompletedProcess([], 0))
            changed = ({}, subprocess.CompletedProcess([], 1, "", f"Error: execution error at (x): {message}"))
            with patch.object(gate.Gate, "run_specs", side_effect=[head, changed]):
                self.assertEqual(mutall.check(job)["status"], verdict)


if __name__ == "__main__":
    unittest.main()

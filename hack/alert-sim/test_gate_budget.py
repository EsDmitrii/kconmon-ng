"""The task under review must never supply its own rule allowances."""
import hashlib
import importlib.util
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("release_gate", Path(__file__).resolve().parents[1] / "gate.py")
gate = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gate)


class BudgetSourceTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.file = root / "hack/rules-test/state-budget.yaml"
        self.file.parent.mkdir(parents=True)
        self.file.write_text("cards: {}\n")
        override = patch.object(gate, "ROOT", str(root))
        override.start()
        self.addCleanup(override.stop)
        env = patch.dict(os.environ, {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}, clear=True)
        env.start()
        self.addCleanup(env.stop)
        gate.git("init", "-q")
        self.g = gate.Gate.__new__(gate.Gate)
        self.g.tmp, self.g.task, self.g.manifest = tmp.name, "test", {}
        self.g.base = gate.git("write-tree").strip()

    def test_bad_revision(self):
        self.g.base = "missing-revision"
        with self.assertRaises(RuntimeError):
            self.g.budget_and_card()

    def test_untrusted_bootstrap(self):
        with self.assertRaises(RuntimeError):
            self.g.budget_and_card()

    def test_bootstrap_snapshot(self):
        data = self.file.read_bytes()
        with patch.object(gate, "INITIAL_BUDGET_SHA256", hashlib.sha256(data).hexdigest()):
            path, _, _ = self.g.budget_and_card()
        self.file.write_text("cards: {extra: {}}\n")
        self.assertEqual(Path(path).read_bytes(), data)

    def test_base_wins_even_if_head_changes(self):
        gate.git("add", "-f", "hack/rules-test/state-budget.yaml")
        self.g.base = gate.git("write-tree").strip()
        self.file.write_text("cards: {extra: {tasks: [test]}}\n")
        path, card, _ = self.g.budget_and_card()
        self.assertIsNone(card)
        self.assertEqual(Path(path).read_text(), "cards: {}\n")

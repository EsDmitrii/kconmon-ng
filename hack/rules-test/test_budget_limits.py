"""Release budget boundaries on the all-on render and with each settled card.

Run: python3 hack/rules-test/test_budget_limits.py (Helm and PyYAML).
"""
import hashlib
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import lint  # noqa: E402


class BudgetLimits(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.budget = yaml.safe_load(Path(lint.DEFAULT_BUDGET).read_text())
        cls.cards = [None, *cls.budget["cards"]]

    def test_approved_budget(self):
        # A fresh --write-budget can make an over-budget render pass its own
        # check. Pin the reviewed data independently of that writer, allowing
        # comments, formatting and mapping order to change. Update this pin
        # only with a reviewed change to the limits or task assignments.
        data = json.dumps(self.budget, sort_keys=True, separators=(",", ":")).encode()
        self.assertEqual(hashlib.sha256(data).hexdigest(),
                         "206b7914fca60ffc159a316a1fcc2654c7332567311b51afd1899282f91550df",
                         "state-budget.yaml differs from the reviewed budget")

    def test_settled_cards_keep_tasks_without_extra_allowances(self):
        self.assertEqual(len(self.budget["cards"]), 12)
        for card, delta in self.budget["cards"].items():
            with self.subTest(card=card):
                self.assertTrue(delta["tasks"])
                self.assertEqual(lint.with_card(self.budget, card),
                                 {k: v for k, v in self.budget.items() if k != "cards"})

    def test_all_on_render(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "rendered.yaml"
            subprocess.run([sys.executable, HERE.parent / "alert-sim/gen.py", "render",
                            "--resolution", "15s", "--out", path], check=True, stdout=subprocess.DEVNULL)
            groups = lint.load_groups(path)
        self.assertEqual(len({r["alert"] for g in groups for r in g["rules"] if "alert" in r}), 30)
        for card in self.cards:
            with self.subTest(card=card):
                self.assertEqual(lint.budget_findings(groups, self.budget, card), [])

    def check_boundary(self, good, bad, message, rule="-"):
        def findings(rules, card):
            return lint.budget_findings([{"name": "boundary", "rules": rules}], self.budget, card)

        for card in self.cards:
            with self.subTest(card=card):
                self.assertEqual(findings(good, card), [])
                issues = findings(bad, card)
                self.assertEqual([(i.check, i.rule) for i in issues], [("state-budget", rule)])
                self.assertIn(message, issues[0].message)

    # Independent boundary fixtures keep exercising the exact ceilings even
    # when an optimization makes the live render cheaper.
    def test_one_extra_byte(self):
        expr = 'up{job="é"}'
        expr = expr.replace("é", "é" + "x" * (7481 - len(expr.encode())))
        self.check_boundary([{"alert": "NodesUnreachable", "expr": expr}],
                            [{"alert": "NodesUnreachable", "expr": "+" + expr}],
                            "7482 B, budget 7481 B", "NodesUnreachable")

    def test_one_extra_window(self):
        rules = [{"record": f"kconmon:r{i}", "expr": f"max_over_time(up[{i}s])"}
                 for i in range(1, 63)]
        repeated = {"record": "kconmon:r62", "expr": "max_over_time(up[61s])"}
        self.check_boundary(rules[:-1] + [repeated], rules, "62 distinct windows, budget 61")

    def test_one_extra_record(self):
        rules = [{"record": f"kconmon:r{i}", "expr": "up"} for i in range(68)]
        self.check_boundary(rules[:-1], rules, "68 records, budget 67")

    def test_one_extra_level(self):
        chain = [{"record": "kconmon:r1", "expr": "up"}]
        for i in range(2, 12):
            chain.append({"record": f"kconmon:r{i}", "expr": f"kconmon:r{i - 1}"})
        self.check_boundary(chain + [{"alert": "NodesUnreachable", "expr": "kconmon:r10"}],
                            chain + [{"alert": "NodesUnreachable", "expr": "kconmon:r11"}],
                            "record depth 11, budget 10", "NodesUnreachable")

    def test_self_reader_approval_is_by_name(self):
        def latch(name):
            return [{"record": name, "expr": f"last_over_time({name}[1m])"}]

        self.check_boundary(latch("kconmon:node_down:bool"), latch("kconmon:other:bool"),
                            "kconmon:other:bool")


if __name__ == "__main__":
    unittest.main()

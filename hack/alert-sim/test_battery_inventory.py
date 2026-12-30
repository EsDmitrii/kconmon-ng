"""A manifest may not hide runnable cells behind an exception."""
from pathlib import Path
import unittest

import battery
import sim


class InventoryTest(unittest.TestCase):
    def test_restored_operator_cells(self):
        # Removing the operator from a manifest would also remove its skip.
        # Require the actual cells at both scrape intervals.
        controller = ("O6-ctrl-rollout.firing", "O6-leader-crash.pending", "O6-leader-crash.firing")
        missing = ("O1-gap1m30s.firing", "O1-gap5m.firing", "O2-promdown5m.firing", "O10-young6m")
        for cards, bases, variants in (
            (("P19", "P19b"), ("29-pmtu-zones", "pmtu-recover"), controller),
            (("P20",), ("pmtu-node-smaller-mtu", "pmtu-recover"), controller),
            (("P21a",), ("21-pair-blocked-10m", "pair-oneway"), controller),
            (("P21b",), ("29-pmtu-zones",), controller),
            (("P25",), ("tcp-policy-lifted-slowly",), ("O10-young6m",)),
            (("AS2", "ASR2", "agent-self"), ("records-missing-verdicts",), missing),
        ):
            expected = {base + interval + "." + variant
                        for base in bases for interval in ("", ".60s") for variant in variants}
            for card in cards:
                manifest = battery.load_manifest(Path(__file__).parent / "battery" / f"{card}.yaml")
                cells = {c.id for c in battery.generate(manifest, 2)[0]}
                self.assertFalse(expected - cells, (card, expected - cells))

    def test_removed_node_is_absent_at_crash(self):
        # Check the reason against the generated timeline, not just its name.
        for card in ("PM3", "PMR2", "PMT", "PMT2"):
            m = battery.load_manifest(Path(__file__).parent / "battery" / f"{card}.yaml")
            overrides = m.pop("override")
            expected = {"pmtu-node-removed" + interval + ".O4-crash-subject.tail"
                        for interval in ("", ".60s")}
            self.assertEqual(set(overrides), expected)
            cells = {c.id: c for c in battery.generate(m, 2)[0]}
            for key in expected:
                events = cells[key].d["timeline"]
                crash = events[-1]
                self.assertEqual(crash["event"], "agent_crash")
                changes = [(sim.dur(e["at"]), e["event"]) for e in events
                           if e.get("node") == crash["node"] and e["event"] in ("node_add", "node_remove")
                           and sim.dur(e["at"]) <= sim.dur(crash["at"])]
                self.assertTrue(changes)
                self.assertEqual(max(changes)[1], "node_remove")

    def test_hover_omissions_are_only_categorical_zone_faults(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery" / "P14.yaml")
        bases = {b.stem: b for b in battery.bases(manifest)[0]}
        _, excluded, _ = battery.generate(manifest, 2)
        omitted = {name for name, op, _ in excluded if op == "O13"}
        self.assertEqual(omitted, {name + suffix for name in (
            "zone-split-plus-node-in-third-zone", "zone-hold-other-pair"
        ) for suffix in ("", ".60s")})
        # A binary partition has no continuously variable fault parameter.
        # Fail if the input gains a parameter that could support a sweep.
        keys = {"iptables": {"node", "direction", "scope"}, "zone_partition": {"zones"},
                "pair_block": {"a", "b"}}
        for name in omitted:
            timeline = bases[name].d["timeline"]
            self.assertTrue(timeline)
            for event in timeline:
                self.assertEqual(set(event) - {"at", "event", "for"}, keys[event["event"]], name)

    def test_no_hidden_exceptions(self):
        # P16 and levels also check their operator-specific reasons in test_battery.
        reasons = {
            "O7": {"no free peer node"},
            "O11": {"no members: no two trouble events start together"},
            "O12": {"an expected alert fires to the end", "the trouble does not end, nothing to repeat"},
            "O13": {"the base names no hover parameter (hover: {event, param, threshold})"},
            "O14": {"two replicas: the sim has one Prometheus; n/a until it models an HA pair"},
        }
        invalid_render = {"lv-d1-group-shrinks-to-one" + interval + ".O14-for-min"
                          for interval in ("", ".60s")}
        for path in sorted((Path(__file__).parent / "battery").glob("*.yaml")):
            with self.subTest(card=path.stem):
                manifest = battery.load_manifest(path)
                cells, excluded, _ = battery.generate(manifest, 2)
                ids = {c.id for c in cells}
                self.assertEqual(len(ids), len(cells))
                if "O14" in manifest.get("operators", []):
                    for base in battery.bases(manifest)[0]:
                        self.assertIn(base.stem + ".O14-extlabel", ids)
                for key, value in (manifest.get("override") or {}).items():
                    if path.stem in ("PM3", "PMR2", "PMT", "PMT2") or (path.stem == "levels" and key in invalid_render):
                        self.assertEqual(set(value), {"skip"})
                    else:
                        self.assertEqual(set(value), {"permanent"}, key)
                        self.assertIn(key, ids)
                for c in cells:
                    self.assertCountEqual(c.d.get("engines", ("prometheus", "vmalert")), ("prometheus", "vmalert"), c.id)
                    self.assertFalse(c.skip or c.known or any(c.d.get(k) for k in ("ignore", "pending", "known")), c.id)
                for name, op, reason in excluded:
                    if op == "O13":
                        self.assertEqual(path.stem, "P14", name)
                    if op == "O4" and path.stem in ("PM3", "PMR2", "PMT", "PMT2"):
                        self.assertIn(name, manifest["override"])
                    elif path.stem == "levels" and op == "O14" and name in invalid_render:
                        self.assertTrue(reason.startswith("render rejection tested in chart-render-check.py,"))
                    else:
                        self.assertIn(reason, reasons.get(op, set()), (name, op))

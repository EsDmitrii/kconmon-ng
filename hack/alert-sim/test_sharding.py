"""The scheduler can change assignment, never the input inventory."""
from collections import Counter
from pathlib import Path
import unittest

import gen
from sharding import profiles, shard


class ShardingTest(unittest.TestCase):
    def test_equal_or_unknown_costs_preserve_stride(self):
        inputs = ["new.yaml", "new.yaml@60s", "a.yaml", "b.yaml", "b.yaml@60s"]
        self.assertEqual(profiles(inputs, shard("1/1")), inputs)
        self.assertEqual(profiles(inputs, shard("2/3")), inputs[1::3])
        self.assertEqual(profiles(inputs, shard("7/7")), [])

    def test_heavy_profiles_are_split_before_filling_with_short_ones(self):
        root = Path(gen.HERE) / "scenarios"
        a = str(root / "history/node-loss-10pct-12m.yaml@60s")
        b = str(root / "history/segment-isolated-three-nodes.yaml@60s")
        inputs = [a, "small.yaml", b, "other.yaml", "new.yaml@slow"]
        left, right = [profiles(inputs, shard(f"{k}/2")) for k in (1, 2)]
        self.assertNotEqual(a in left, b in left)
        self.assertCountEqual(left + right, inputs)
        self.assertEqual(left, profiles(inputs, shard("1/2")))

    def test_ci_inventory_once_with_isolated_replays_and_long_histories(self):
        import server_gate
        import sim

        specs = gen.scenario_specs([str(Path(gen.HERE) / "scenarios")])
        groups = [profiles(specs, shard(f"{k}/18")) for k in range(1, 19)]
        self.assertEqual(Counter(s for group in groups for s in group), Counter(specs))
        heavy = server_gate.LARGE_FIXTURES.keys() | server_gate.LOSS_TICKS.keys()
        for group in groups:
            self.assertTrue(group)
            serial = [sc.name for sc in map(sim.Scenario.load, group)
                      if sc.name in heavy or sc.t0 + sc.cluster.duration >= 24 * 3600]
            self.assertLessEqual(len(serial), 1, serial)

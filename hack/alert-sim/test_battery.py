"""Regression tests for peer departures and pod replacements in generated scenarios."""
from pathlib import Path
import copy
import unittest

import battery


class PermanentControlTest(unittest.TestCase):
    def test_shared_operator_cells_have_one_contract(self):
        def scenarios(card):
            manifest = battery.load_manifest(Path(__file__).parent / "battery" / f"{card}.yaml")
            return {cell.id: {k: v for k, v in cell.d.items()
                              if k not in {"name", "description", "source", "row"}}
                    for cell in battery.generate(manifest, 2)[0]}

        for cards, base, variants in (
            (("AS2", "ASR2", "agent-self"), "reboot-then-pending", ("O12-repeat6m",)),
            (("P16", "REG1"), "degraded-cluster-onset-staggered",
             ("O11-onset3m", "O12-repeat6m", "O12-repeat14m", "O12-stray30s")),
        ):
            canonical = scenarios(cards[0])
            for card in cards[1:]:
                actual = scenarios(card)
                for interval in ("", ".60s"):
                    for operator in variants:
                        key = f"{base}{interval}.{operator}"
                        with self.subTest(card=card, cell=key):
                            self.assertEqual(canonical[key], actual[key])

    def test_operator_and_permanent_control_share_inputs(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P16.yaml")
        key = "cluster-chronic-tail.60s.O12-repeat6m"
        ref = manifest["override"][key]["permanent"]
        cell = next(c for c in battery.generate(manifest, 2)[0] if c.id == key)
        self.assertEqual(len(cell.d["expect"]), 4)
        for field, value in (("timeline", cell.d["timeline"][:-1]),
                             ("cluster", {**cell.d["cluster"], "duration": "1h"}),
                             ("model", "2.5.2"), ("vmalert", {"evalDelay": "30s"}),
                             ("values", {"prometheusRule.nodeNetworkDegraded.enabled": False})):
            with self.subTest(field=field), self.assertRaisesRegex(battery.sim.SpecError, field):
                battery.permanent_expectations({**cell.d, field: value}, ref)

    def test_records_and_handover_are_preserved(self):
        def reapply(path, profile=None):
            control = battery.Base({"spec": path}, profile).d
            generated = copy.deepcopy(control)
            for key in ("expect_records", "handover"):
                generated.pop(key, None)
            battery.permanent_expectations(generated, path + "@" + (profile or ""))
            self.assertEqual(generated, control)

        reapply("group/three-dead-stagger-n7.yaml")
        reapply("degraded/repeat-staggered-recovery.yaml", "repeat6m")


class DepartingSourceTest(unittest.TestCase):
    def test_tcp_restart_controls_are_identical_across_manifests(self):
        def cases(task):
            manifest = battery.load_manifest(Path(__file__).parent / f"battery/{task}.yaml")
            base = next(b for b in battery.bases(manifest)[0] if b.stem == "tcp-policy-lifted-slowly")
            cells = battery.operator_cells(base, "O4", {}, 2)
            firing, = (c.d for c in cells if c.anchor == "firing")
            self.assertNotIn("expect_records", firing)
            return {c.variant: c.d for c in cells if c.anchor == "tail"}

        rows = cases("D2")
        self.assertEqual(rows, cases("P25"))
        start = rows["crash-subject"]
        late = rows["crash-subject-after-hold"]
        lifted = rows["crash-subject-lift-all"]
        self.assertEqual(start["timeline"][-1]["at"], "28m")
        self.assertEqual(late["timeline"], start["timeline"][:-1] + [{**start["timeline"][-1], "at": "29m30s"}])
        self.assertEqual([x["for"] for x in lifted["timeline"][4:7]], ["27m"] * 3)
        self.assertEqual([x["expect_records"][-1]["value"] for x in (start, late, lifted)], [0, 0.5, 0])
        self.assertEqual(late["expect"][0]["to"], ["32m30s", "35m30s"])

    def test_only_departing_pair_changes(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P7.yaml")
        bases, _ = battery.bases(manifest)
        cuts = [b for b in bases if b.spec == "node/ingress-cut-nnd-off.yaml"]
        self.assertEqual({b.res for b in cuts}, {15, 60})
        for base in cuts:
            for op in ("O7", "O8"):
                for cell in battery.operator_cells(base, op, {}, 2):
                    with self.subTest(cell=cell.id):
                        original, = battery.cell_dict(base, cell.id)["expect"]
                        if cell.variant == "join2":
                            expected = [original]
                            if base.res == 15:
                                labels = dict(original["labels"], source_node=["nb1", "nb2"])
                                expected.append({**original, "labels": labels, "from": ["16m30s", "17m30s"]})
                            self.assertEqual(cell.d["expect"], expected)
                            continue
                        group, *single = cell.d["expect"]
                        labels = original["labels"]
                        remaining = [n for n in labels["source_node"] if n != base.peer()]
                        self.assertEqual(len(remaining), 5)
                        self.assertEqual(group, {**original, "labels": dict(labels, source_node=remaining)})
                        if cell.variant == "reboot5m":
                            pair = dict(labels, source_node=base.peer())
                            self.assertEqual(single[0]["labels"], pair)
                            self.assertEqual(single[0]["to"], cell.d["timeline"][-1]["at"])
                            if base.res == 15:
                                self.assertEqual(single[1:], [{**original, "labels": pair, "from": ["18m", "19m"]}])
                            else:
                                self.assertEqual(len(single), 1)
                        elif op == "O7":
                            self.assertEqual(single, [])
                        else:
                            removed, = single
                            self.assertEqual(removed["labels"], dict(labels, source_node=base.peer()))
                            # At 60s the usual slack extends past removal at 9m.
                            expected = ["3m", "9m"] if base.res == 60 else original["from"]
                            self.assertEqual(removed["from"], expected)
                            self.assertEqual(removed["to"], cell.d["timeline"][-1]["at"])


class LevelsCoverageTest(unittest.TestCase):
    def test_only_the_two_rejected_minima_are_outside_the_episode_matrix(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/levels.yaml")
        generated = battery.generate({**manifest, "override": {}}, 2)[0]
        runs, skipped, _ = battery.generate(manifest, 2)
        refused = {f"lv-d1-group-shrinks-to-one{profile}.O14-for-min" for profile in ("", ".60s")}
        expected = {cell.id for cell in generated} - refused
        self.assertEqual(len(expected), 544)
        self.assertEqual({cell.id for cell in runs}, expected)
        self.assertEqual(len(runs), len(expected))
        for cell in generated:
            if cell.id in refused:
                self.assertEqual(cell.d["values"], {"prometheusRule.nodesUnreachable.for": "30s"})
        reasons = {name: why for name, op, why in skipped if name in refused}
        self.assertEqual(set(reasons), refused)
        for why in reasons.values():
            self.assertIn("chart-render-check.py", why)
        for cell in runs:
            with self.subTest(cell=cell.id):
                engines = cell.d.get("engines", ("prometheus", "vmalert"))
                self.assertEqual(set(engines), {"prometheus", "vmalert"})
                self.assertFalse(any(cell.d.get(k) for k in ("pending", "ignore", "known")))


class RenderVariantTest(unittest.TestCase):
    def test_p16_has_no_unexplained_omissions(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P16.yaml")
        cells, skipped, _ = battery.generate(manifest, 2)
        expected = []
        for suffix in ("", ".60s"):
            for base in ("cluster-moderate-loss", "cluster-chronic-tail"):
                expected.append((base + suffix, "O7", "no free peer node"))
            # Every base accepts external labels. They cannot model a second replica.
            for base in ("cluster-moderate-loss", "cluster-chronic-tail",
                         "degraded-cluster-onset-staggered", "degraded-cluster-staggered"):
                expected.append((base + suffix, "O14",
                                 "two replicas: the sim has one Prometheus; n/a until it models an HA pair"))
        self.assertCountEqual(skipped, expected)
        self.assertEqual(len({c.id for c in cells}), len(cells))
        variants = ("for-min", "off-nodeNetworkLossChronic", "off-tcpChecksFailing",
                    "off-kconmonAgentUnresponsive", "extlabel")
        renders = [f"cluster-moderate-loss{suffix}.O14-{variant}"
                   for suffix in ("", ".60s") for variant in variants]
        renders.extend(f"{base}{suffix}.O14-extlabel"
                       for base in ("cluster-chronic-tail", "degraded-cluster-onset-staggered",
                                    "degraded-cluster-staggered") for suffix in ("", ".60s"))
        self.assertCountEqual((c.id for c in cells if ".O14-" in c.id), renders)
        for cell in cells:
            for flag in ("known", "pending", "ignore"):
                self.assertFalse(cell.d.get(flag), (cell.id, flag))

    def test_disabled_uplink_requires_silence_only_in_the_off_variant(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/UT6b.yaml")
        bases, _ = battery.bases(manifest)
        base = next(b for b in bases if b.stem == "uplink-hover")
        off, labelled, _ = battery.operator_cells(base, "O14", {}, 2)
        self.assertEqual(off.id, "uplink-hover.O14-off-nodeUplinkDegraded")
        self.assertIs(off.d["values"]["prometheusRule.nodeUplinkDegraded.enabled"], False)
        self.assertIs(off.d["expect_silent"], True)
        self.assertNotIn("expect", off.d)
        self.assertEqual(labelled.d["expect"][0]["alert"], "NodeUplinkDegraded")
        base.d["expect"].append({"alert": "NodeLost"})
        with self.assertRaises(battery.sim.SpecError):
            battery.operator_cells(base, "O14", {}, 2)


class EpisodeWindowTest(unittest.TestCase):
    def test_external_gap_seven_missing_scrapes_exhaust_the_leader_timer(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/OPT1e.yaml")
        base = next(b for b in battery.bases(manifest)[0] if b.stem == "external-gap.60s")
        for op in ("O1", "O2"):
            for cell in battery.operator_cells(base, op, {}, 2):
                if op == "O2" and cell.anchor == "firing":
                    page, prom, vm = cell.d["expect"]
                    self.assertEqual([page], base.d["expect"])
                    for entry, engine, tick in ((prom, "prometheus", "16m30s"), (vm, "vmalert", "17m")):
                        self.assertEqual(entry["alert"], "KconmonControllerDown")
                        self.assertEqual((entry["engine"], entry["from"], entry["to"]), (engine, tick, tick))
                else:
                    self.assertEqual(len(cell.d["expect"]), 1)

    def test_uplink_young_history_replays_base_packets(self):
        def increments(sc, shift=0):
            result = {}
            for name, points in battery.sim.simulate(sc).series.items():
                if not name.startswith(("kconmon_ng_udp_packets_", "kconmon_ng_uplink_packets_",
                                        "kconmon_ng_icmp_results_", "kconmon_ng_tcp_results_")):
                    continue
                start = sc.t0 + shift
                prev = points.get(start - sc.cluster.scrape, 0)
                changes = []
                for t in range(start, start + 18 * 60, sc.cluster.scrape):
                    now = points.get(t, 0)
                    changes.append(now - prev)
                    prev = now
                result[name] = changes
            self.assertTrue(result)
            return result

        manifest = battery.load_manifest(Path(__file__).parent / "battery/UT6a.yaml")
        checked = []
        for base in battery.bases(manifest)[0]:
            if base.subject != "n10":
                continue
            cell, = battery.operator_cells(base, "O10", {}, 2)
            young = battery.sim.Scenario.from_dict(cell.d, path=base.path)
            self.assertEqual(young.t0, 360)
            original = increments(base.sc)
            self.assertEqual(original, increments(young))
            for repeat in battery.operator_cells(base, "O12", {}, 2):
                if repeat.variant in ("repeat6m", "repeat14m"):
                    scenario = battery.sim.Scenario.from_dict(repeat.d, path=base.path)
                    shift = battery.sim.dur(scenario.timeline[-1]["at"])
                    self.assertEqual(original, increments(scenario, shift))
            checked.append(base.sc.cluster.scrape)
        self.assertEqual(sorted(checked), [15, 60])

    def test_uplink_verdicts_stall_is_additive(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/UT6a.yaml")
        seen = 0
        for base in battery.bases(manifest)[0]:
            cells = battery.operator_cells(base, "O3", {"rule_hole": "rule_hole"}, 2)
            by_id = {(cell.variant, cell.anchor): cell.d for cell in cells}
            for cell in cells:
                hole = cell.d["timeline"][-1]
                if "groups" in hole:
                    self.assertEqual(base.subject, "n10")
                    self.assertEqual(hole["groups"], ["kconmon-verdicts"])
                    original = by_id["hole" + hole["for"], cell.anchor]
                    self.assertNotIn("groups", original["timeline"][-1])
                    self.assertEqual(hole, {**original["timeline"][-1], "groups": ["kconmon-verdicts"]})
                    self.assertEqual(cell.d["expect"], original["expect"])
                    seen += 1
        self.assertEqual(seen, 12)

    def test_external_gap_only_splits_beyond_both_timers(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/OPT1e.yaml")
        base = next(b for b in battery.bases(manifest)[0] if b.stem == "external-gap")
        page, = base.d["expect"]
        for op, alert in (("O1", "KconmonControllerNotScraped"), ("O2", "KconmonControllerDown")):
            for cell in battery.operator_cells(base, op, {}, 2):
                gap = cell.d["timeline"][-1]
                self.assertEqual(cell.d["timeline"][:-1], base.d["timeline"])
                if cell.anchor == "firing" and battery.sim.dur(gap["for"]) == 300:
                    first, second, controller = cell.d["expect"]
                    self.assertEqual(first, {**page, "to": ["12m", "12m30s"]})
                    self.assertEqual(second, {**page, "from": ["16m", "17m"]})
                    self.assertEqual(controller["alert"], alert)
                else:
                    self.assertEqual(len(cell.d["expect"]), 1)

    def test_uplink_crash_at_repair_ends_only_its_own_page(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/UT6a.yaml")
        seen = set()
        for base in battery.bases(manifest)[0]:
            if not base.entry.get("uplink_crash_at_repair"):
                # Segment restarts have a separate, cross-battery locus contract.
                self.assertEqual(base.spec, "node/uplink-segment-loss.yaml")
                continue
            for cell in battery.operator_cells(base, "O4", {}, 2):
                crash = cell.d["timeline"][-1]
                page_set = battery.widen(base.d, base, 0)
                if crash["node"] == "n10":
                    seen.add(base.res)
                    page, = page_set
                    end = "17m" if base.res == 15 else "19m"
                    self.assertEqual(crash["at"], end)
                    page["from"][1] = "16m30s" if base.res == 15 else "18m30s"
                    page["to"] = [end, end]
                self.assertEqual(cell.d["expect"], page_set)
        self.assertEqual(seen, {15, 60})

    def test_uplink_gap_cannot_force_a_page_past_recovery(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/UT6a.yaml")
        bases, _ = battery.bases(manifest)
        checked = set()
        for base in bases:
            if not base.entry.get("uplink_gap_same_page"):
                continue
            for op in ("O1", "O2"):
                for cell in battery.operator_cells(base, op, {}, 2):
                    gap = battery.sim.dur(cell.d["timeline"][-1]["for"])
                    if gap == 300 and (cell.anchor == "pending" or (cell.anchor == "firing" and base.res == 60)):
                        checked.add((base.res, op, cell.anchor))
                        self.assertEqual(cell.d["expect"], battery.widen(base.d, base, 0))
                        e, = cell.d["expect"]
                        self.assertEqual(e["from"][1], "19m30s" if base.res == 60 else "16m30s")
                        self.assertEqual(e["to"], ["19m30s", "24m"] if base.res == 60 else ["17m30s", "19m30s"])
                        self.assertEqual(e["annotations"]["locus"], "uplink of n10")
                    elif cell.anchor in ("pending", "firing"):
                        self.assertEqual(cell.d["expect"], battery.widen(base.d, base, gap))
        self.assertEqual(checked, {(r, op, a) for op in ("O1", "O2")
                                   for r, a in ((15, "pending"), (60, "pending"), (60, "firing"))})

    def test_warm_second_onset_preserves_first_and_both_repairs(self):
        for task in ("DGR2", "FLOOR", "OPT1a", "OPT1d", "P16", "REPAIR"):
            manifest = battery.load_manifest(Path(__file__).parent / f"battery/{task}.yaml")
            for base in battery.bases(manifest)[0]:
                if base.spec not in ("degraded/strong-loss-recovery.yaml", "degraded/cluster-moderate-loss.yaml"):
                    continue
                first = battery.widen(base.d, base, 0)
                for cell in battery.operator_cells(base, "O12", {}, 2):
                    expected = list(first)
                    if cell.variant in ("repeat6m", "repeat14m"):
                        gap = 360 if cell.variant == "repeat6m" else 840
                        second = battery.widen(base.d, base, 0, shift=base.recovery() + gap)
                        if gap == 360 and base.res == 15:
                            second = [{**page, "from": "29m30s"} for page in second]
                        expected += second
                    self.assertEqual(cell.d["expect"], expected)

    def test_short_cluster_repeat_has_no_second_page(self):
        for task in ("OPT1a", "REG1"):
            manifest = battery.load_manifest(Path(__file__).parent / f"battery/{task}.yaml")
            seen = set()
            for base in battery.bases(manifest)[0]:
                if not base.entry.get("repeat6m_pulse"):
                    continue
                seen.add(base.res)
                cells = {c.variant: c.d for c in battery.operator_cells(base, "O12", {}, 2)}
                short = cells["stray-all6m"]
                long = cells["repeat6m"]
                n = len(base.d["timeline"])
                self.assertEqual(len(long["timeline"]), 2 * n)
                self.assertEqual(short["timeline"], long["timeline"][:n] +
                                 [{**e, "at": battery.at(base.recovery() + 360), "for": "30s"}
                                  for e in long["timeline"][n:]])
                self.assertEqual(short["cluster"], long["cluster"])
                self.assertEqual(short["expect"], battery.widen(base.d, base, 0))
                self.assertEqual(len(cells["stray30s"]["timeline"]), n + 1)
                for gap in (6, 14):
                    shift = base.recovery() + gap * 60
                    second = battery.widen(base.d, base, 0, shift=shift)
                    if task == "OPT1a" and base.res == 15 and gap == 6:
                        second = [{**page, "from": "29m30s"} for page in second]
                    repeat = cells[f"repeat{gap}m"]
                    if task == "REG1" and base.res == 15:
                        if gap == 6:
                            second[1]["from"] = "32m30s"
                        self.assertEqual(repeat["handover"], [{"from": "NodeNetworkDegraded",
                                                               "to": "ClusterNetworkDegraded",
                                                               "max_gap": "1e", "max_overlap": "1e"}])
                        owners = repeat["expect"][len(short["expect"]) + len(second):]
                        self.assertTrue(all(p["alert"] == "NodeNetworkDegraded" for p in owners))
                        actual = [(p["engine"], p["labels"]["node"], p["from"], p["to"]) for p in owners]
                        expected = [("prometheus", "n1", "30m30s", "40m30s"),
                                    ("prometheus", ["n2", "n3"], "31m", "40m30s"),
                                    ("vmalert", "n1", "30m30s", "32m30s")] if gap == 6 else [
                                        ("vmalert", ["n1", "n2", "n3"], "46m30s", "48m30s")]
                        self.assertEqual(actual, expected)
                        second.extend(owners)
                    self.assertEqual(repeat["expect"], short["expect"] + second)
            self.assertEqual(seen, {15, 60})

    def test_uplink_repeat_keeps_two_pages_and_their_locus(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/UT6a.yaml")
        seen = set()
        for base in battery.bases(manifest)[0]:
            cells = battery.operator_cells(base, "O12", {}, 2)
            by_variant = {cell.variant: cell.d for cell in cells}
            variants = {"repeat6m", "repeat14m", "stray30s"}
            if base.subject in ("n5", "n10"):
                variants.add("repeat6m-uplink-off")
                ref = by_variant["repeat6m"]
                ctrl = by_variant["repeat6m-uplink-off"]
                self.assertEqual(ctrl["timeline"], ref["timeline"])
                self.assertEqual(ctrl["expect_records"], [{"record": "kconmon:uplink_locus:code",
                                                          "labels": {"node": "all"}, "value": "absent"}])
                self.assertEqual(ctrl["cluster"], {**ref["cluster"], "checkers": {"uplink": False}})
                self.assertTrue(all("locus" in p["annotations"] for p in ref["expect"]))
                self.assertEqual(ctrl["expect"], [{k: v for k, v in p.items() if k != "annotations"}
                                                  for p in ref["expect"]])
            self.assertEqual(set(by_variant), variants)
            for cell in cells:
                if cell.variant == "repeat6m-uplink-off":
                    continue
                pages = cell.d["expect"]
                first = battery.widen(base.d, base, 0)
                self.assertEqual(pages[:len(first)], first)
                second = pages[len(first):]
                if cell.variant == "stray30s":
                    self.assertFalse(second)
                    continue
                shift = battery.sim.dur(cell.d["timeline"][-1]["at"])
                cold = battery.widen(base.d, base, 0, shift=shift)
                if base.subject == "n10" and base.res == 60 and cell.variant == "repeat6m":
                    self.assertEqual(second, [{**cold[0], "engine": engine, "from": [tick, tick]}
                                              for engine, tick in (("prometheus", "27m30s"), ("vmalert", "28m30s"))])
                    continue
                if base.subject != "n5" or cell.variant != "repeat6m":
                    self.assertEqual(second, cold)
                    continue
                seen.add(base.res)
                for engine in ("prometheus", "vmalert"):
                    actual = [p for p in second if p.get("engine", engine) == engine]
                    self.assertEqual(len(actual), len(cold))
                    for page, orig in zip(actual, cold):
                        onset = ["30m", "31m30s"] if base.res == 60 else ["29m30s", "30m"]
                        if base.res == 15 and orig["labels"]["node"] == "n5":
                            onset = ["39m" if engine == "prometheus" else "29m30s"] * 2
                        self.assertEqual({k: v for k, v in page.items() if k != "engine"}, {**orig, "from": onset})
        self.assertEqual(seen, {15, 60})

    def test_pair_gap_does_not_push_the_page_past_repair(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P21a.yaml")
        bases, _ = battery.bases(manifest)
        for base in bases:
            for op in ("O1", "O2"):
                for cell in battery.operator_cells(base, op, {}, 2):
                    gap = battery.sim.dur(cell.d["timeline"][-1]["for"])
                    if cell.anchor == "pending" and gap == 300 and base.res == 60:
                        self.assertEqual(cell.d["expect"], battery.widen(base.d, base, 0))
                        self.assertEqual(cell.d["expect"][0]["to"], ["11m30s", "18m30s"])
                    elif cell.anchor in ("pending", "firing"):
                        self.assertEqual(cell.d["expect"], battery.widen(base.d, base, gap))

    def setUp(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/OPT1e.yaml")
        bases, _ = battery.bases(manifest)
        self.base = next(b for b in bases if b.stem == "external-two-sources.60s")

    def test_external_repair_at_resume_requires_fresh_failure_to_page(self):
        for op in ("O1", "O2"):
            cells = battery.operator_cells(self.base, op, {}, 2)
            pending = {c.variant: c.d for c in cells if c.anchor == "pending"}
            key = "gap5m" if op == "O1" else "promdown5m"
            repaired, ongoing = pending[key], pending[key + "-still-down"]
            self.assertTrue(repaired["expect_silent"])
            self.assertNotIn("expect", repaired)
            fault, gap = repaired["timeline"]
            self.assertEqual((fault["for"], gap["at"], gap["for"]), ("10m", "5m", "5m"))
            self.assertEqual(ongoing["timeline"], [{**fault, "for": "12m"}, gap])
            page, = ongoing["expect"]
            self.assertEqual(page["labels"], self.base.d["expect"][0]["labels"])
            self.assertEqual(page["from"], ["11m", "13m"])
            self.assertEqual(page["to"], ["14m", "16m"])
            if op == "O1":
                self.assertIn("expect", pending["gap1m30s"])

    def test_after_gap_cannot_force_a_recovered_page_to_the_gap(self):
        for op in ("O1", "O2"):
            cells = battery.operator_cells(self.base, op, {}, 2)
            cell = next(c for c in cells if c.anchor == "after" and c.variant.endswith("5m"))
            self.assertEqual(cell.d["timeline"][-1]["at"], "16m")
            self.assertEqual(cell.d["expect"], battery.widen(self.base.d, self.base, 0))

    def test_later_gap_preserves_the_earlier_node_handover(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/levels.yaml")
        bases, _ = battery.bases(manifest)
        base = next(b for b in bases if b.stem == "lv-u2-second-node-joins.60s")
        for op in ("O1", "O2"):
            for cell in battery.operator_cells(base, op, {}, 2):
                gap = battery.sim.dur(cell.d["timeline"][-1]["for"])
                expected = battery.widen(base.d, base, gap)
                if cell.anchor in ("after", "tail") and gap == 300:
                    expected[:2] = base.d["expect"][:2]
                    self.assertEqual(cell.d["handover"], [{"from": "NodeLost", "to": "NodesUnreachable",
                        "max_gap": "1e", "max_overlap": {"prometheus": "3e", "vmalert": "7e"}}])
                else:
                    self.assertNotIn("handover", cell.d)
                self.assertEqual(cell.d["expect"], expected)

    def test_gap_at_pending_keeps_both_failures_and_the_oracle(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/levels.yaml")
        bases, _ = battery.bases(manifest)
        for profile, when in [("", "1m"), (".60s", "4m")]:
            base = next(b for b in bases if b.stem == "lv-u2-second-node-joins" + profile)
            for op in ("O1", "O2", "O6"):
                for cell in battery.operator_cells(base, op, {}, 2):
                    if cell.anchor != "pending":
                        continue
                    self.assertEqual(cell.d["timeline"][:-1], base.d["timeline"])
                    event = cell.d["timeline"][-1]
                    self.assertEqual(event["at"], "1m" if op == "O6" else when)
                    if op in ("O1", "O2"):
                        gap = battery.sim.dur(event["for"])
                        self.assertEqual(cell.d["expect"], battery.widen(base.d, base, gap))

    def test_pmtu_hidden_departure_and_warm_repeat(self):
        for family in ("PM3", "PMR2", "PMT", "PMT2", "P19", "P19b"):
            manifest = battery.load_manifest(Path(__file__).parent / "battery" / (family + ".yaml"))
            cells = {c.id: c.d for c in battery.generate(manifest, 2)[0]}
            for suffix in ("", ".60s"):
                if family.startswith("P19"):
                    for delay in ("6m", "14m"):
                        first, second = cells[f"pmtu-recover{suffix}.O12-repeat{delay}"]["expect"]
                        start = 1200 + battery.sim.dur(delay)
                        self.assertEqual(second["labels"], first["labels"])
                        self.assertEqual(second["from"], [battery.at(start + 360),
                                                          battery.at(start + (480 if suffix else 450))])
                else:
                    for op in ("O1-gap5m", "O2-promdown5m"):
                        cell = cells[f"pmtu-node-removed{suffix}.{op}.firing"]
                        page, = cell["expect"]
                        self.assertEqual(page["to"], ["19m30s", "20m30s"] if suffix else ["16m", "17m"])
                        self.assertEqual(page["from"], ["8m", "12m"] if suffix else ["8m30s", "10m"])

    def test_monitor_gap_keeps_partition_ownership(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/D2F.yaml")
        cells = {c.id: c.d for c in battery.generate(manifest, 2)[0]}
        cell = cells["28-two-zones.60s.O2-promdown5m.pending"]
        self.assertEqual(cell["timeline"][-1], {"event": "prometheus_down", "at": "2m", "for": "5m"})
        self.assertEqual([entry["alert"] for entry in cell["expect"]], ["ZonePartition"])

    def test_gap_hides_deletion_or_hang_without_moving_recovery(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/PMT2.yaml")
        bases, _ = battery.bases(manifest)
        for stem in ("pmtu-dest-removed", "pmtu-zone-order"):
            base = next(b for b in bases if b.stem == stem)
            for op in ("O1", "O2"):
                for cell in battery.operator_cells(base, op, {}, 1):
                    gap = battery.sim.dur(cell.d["timeline"][-1]["for"])
                    if gap == 90:
                        self.assertEqual(cell.d["expect"], battery.widen(base.d, base, gap))
                    elif stem == "pmtu-dest-removed":
                        self.assertEqual(cell.d["expect"], [{**base.d["expect"][0], "to": "17m"}])
                    else:
                        node, zone = cell.d["expect"]
                        self.assertEqual(node, {**base.d["expect"][0], "from": ["18m", "20m30s"]})
                        self.assertEqual(zone, base.d["expect"][1])

    def test_busy_node_rearms_only_after_pending_stall(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/REG2.yaml")
        bases, _ = battery.bases(manifest)
        base, = bases
        cells = battery.operator_cells(base, "O3", {"rule_hole": "rule_hole"}, 2)
        self.assertEqual(len(cells), 8)
        for cell in cells:
            hole = cell.d["timeline"][-1]
            alert, = cell.d["expect"]
            original, = battery.widen(base.d, base, battery.sim.dur(hole["for"]),
                                     stall=battery.sim.dur(hole["at"]))
            self.assertEqual(alert["to"], original["to"])
            if cell.anchor == "pending":
                self.assertEqual(hole["at"], "10m30s")
                self.assertEqual(alert["from"], {"2m": "15m30s", "5m": "18m30s"}[hole["for"]])
                owner, = cell.d["expect_records"]
                self.assertEqual((owner["labels"], owner["value"]), ({"node": "n5"}, 0))
            else:
                self.assertEqual(alert, original)

    def test_moderate_loss_stalls_both_before_and_after_firing(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/OPT1a.yaml")
        bases, _ = battery.bases(manifest)
        profiles = set()
        for base in bases:
            if not base.spec.endswith("/cluster-moderate-loss.yaml"):
                continue
            profiles.add(base.res)
            young, = battery.operator_cells(base, "O10", {}, 2)
            self.assertEqual(young.d["cluster"]["warmup"], "6m")
            self.assertEqual(young.d["expect"], [dict(e, **{"from": "10m"})
                                                 for e in battery.widen(base.d, base, 0)])
            caps = {"rule_hole": "rule_hole"}
            cells = battery.operator_cells(base, "O3", caps, 2)
            self.assertEqual(len(cells), 4)
            for cell in cells:
                hole = cell.d["timeline"][-1]
                self.assertEqual(hole["at"], "10m" if cell.anchor == "pending" else "15m")
                expected = battery.widen(base.d, base, battery.sim.dur(hole["for"]),
                                         stall=battery.sim.dur(hole["at"]))
                if cell.anchor == "pending":
                    for e in expected:
                        e["from"] = {"2m": "15m", "5m": "18m"}[hole["for"]]
                self.assertEqual(cell.d["expect"], expected)
            self.assertEqual(base.anchors, {"firing": 600})
        self.assertEqual(profiles, {15, 60})

    def test_pending_stall_ends_at_earliest_recovery(self):
        cells = battery.operator_cells(self.base, "O3", {"rule_hole": "rule_hole"}, 2)
        cell = next(c for c in cells if c.anchor == "pending" and c.variant == "hole5m")
        entry, = cell.d["expect"]
        self.assertEqual(entry["from"], ["4m30s", "10m"])
        self.assertEqual(entry["to"], ["10m", "21m30s"])


class PendingRolloutTest(unittest.TestCase):
    def test_pending_repeat_preserves_the_rolling_majority(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/AS2.yaml")
        bases = [b for b in battery.bases(manifest)[0] if b.spec == "agent/reboot-then-pending.yaml"]
        self.assertEqual({b.res for b in bases}, {15, 60})
        for base in bases:
            cells = battery.operator_cells(base, "O12", {}, 2)
            self.assertEqual({c.variant for c in cells}, {"repeat6m", "repeat14m", "stray30s"})
            for cell in cells:
                expected = battery.widen(base.d, base, 0)
                if cell.variant != "stray30s":
                    shift = battery.sim.dur(cell.d["timeline"][-1]["at"]) - 300
                    expected += battery.widen(base.d, base, 0, shift=shift)
                if cell.variant == "repeat6m":
                    expected[1]["from"] = "43m" if base.res == 15 else "43m30s"
                    cleared, back = cell.d["expect_records"]
                    self.assertEqual((cleared["value"], back["value"]), (0, 1))
                    self.assertEqual(back["labels"], {"node": "n6"})
                self.assertEqual(cell.d["expect"], expected)

    def test_only_the_replaced_pods_recovery_moves(self):
        for profile, end in [(None, "23m44s"), ("60s", "25m44s")]:
            base = battery.Base({"spec": "agent/reboot-then-pending.yaml", "anchors": {"firing": "20m"}}, profile)
            cell, = battery.operator_cells(base, "O5", {}, 1)
            expected, = battery.cell_dict(base, cell.id)["expect"]
            expected["to"] = ["21m44s", end]
            self.assertEqual(cell.d["expect"], [expected])
            self.assertEqual(base.d["expect"][0]["to"][0], "35m")
            for anchor in ("2m", "34m", "40m"):
                base.anchors["firing"] = battery.sim.dur(anchor)
                other, = battery.operator_cells(base, "O5", {}, 1)
                self.assertEqual(other.d["expect"], battery.cell_dict(base, other.id)["expect"])


class LocusChangeTest(unittest.TestCase):
    def test_planned_segment_reboot_only_changes_departing_node(self):
        def cases(task):
            manifest = battery.load_manifest(Path(__file__).parent / f"battery/{task}.yaml")
            return {cell.id: cell.d for base in battery.bases(manifest)[0]
                    if base.spec == "node/uplink-segment-loss.yaml"
                    for cell in battery.operator_cells(base, "O7", {}, 2)}

        def pages(case):
            out = {}
            for entry in case["expect"]:
                nodes = entry["labels"]["node"]
                for node in nodes if isinstance(nodes, list) else [nodes]:
                    out[node] = {**entry, "labels": dict(entry["labels"], node=node)}
            return out

        rows = cases("D2")
        self.assertEqual(len(rows), 18)
        self.assertEqual(cases("UT6a"), rows)
        for name, case in rows.items():
            event = case["timeline"][-1]
            if "still-down" in name:
                self.assertEqual(case["timeline"][0]["for"], "40m")
                self.assertEqual([p["labels"]["node"] for p in case["expect"]], ["n5", "n6", "n7", "n7"])
                continue
            if event["event"] != "reboot":
                continue
            node = event["node"]
            stem, anchor = name.split(".O7-")[0], name.split(".")[-1]
            live = rows[f"{stem}.O7-cordon-{node}.{anchor}"]
            self.assertEqual(case["timeline"][:-1], live["timeline"])
            expected = pages(live)
            self.assertEqual(set(expected), {"n5", "n6", "n7"})
            if anchor == "pending":
                del expected[node]
            else:
                expected[node]["to"] = ["16m30s", "17m30s"]
                expected[node]["from"] = [expected[node]["from"][0], "16m"]
            self.assertEqual(pages(case), expected)


    def test_restart_pair_changes_only_crash_observation_and_local_contract(self):
        sim = battery.sim
        manifest = battery.load_manifest(Path(__file__).parent / "battery/D2.yaml")
        pairs = 0
        for base in battery.bases(manifest)[0]:
            if base.spec not in ("node/uplink-segment-loss.yaml", "degraded/strong-loss-recovery.yaml"):
                continue
            cells = {(c.variant, c.anchor): c.d for c in battery.operator_cells(base, "O4", {}, 2)}
            for (variant, anchor), control in cells.items():
                if not variant.endswith("-between"):
                    continue
                pairs += 1
                aligned = cells[variant.removesuffix("-between"), anchor]
                crash = aligned["timeline"][-1]
                node, when = crash["node"], sim.dur(crash["at"])
                self.assertEqual(control["timeline"], aligned["timeline"][:-1] + [dict(crash, at=sim.fmt(when + 1))])
                for case, observed in ((aligned, {when}), (control, set())):
                    sc = sim.Scenario.from_dict(case)
                    world = sim.simulate(sc)
                    samples = world.select("kconmon_ng_node_agent_pod", node=node, state="crashloop")
                    self.assertEqual({t - sc.t0 for _, s in samples for t, v in s.items() if v == 1}, observed)
                    starts = world.select("kconmon_ng_agent_container_started_seconds", node=node)
                    self.assertEqual(len({v for _, s in starts for v in s.values() if v is not None}), 2)
                for local, original in zip(aligned["expect"], control["expect"], strict=True):
                    if local["labels"]["node"] == node:
                        self.assertEqual(sim.dur(local["to"][1]), when)
                        self.assertGreater(sim.dur(original["to"][0]), when)
                    elif base.res == 15:
                        lag = base.ev if original["engine"] == "vmalert" else 0
                        self.assertEqual(sim.dur(original["locus_steps"][0][0]), when + 2 * base.ev + lag)
                        self.assertEqual(original["locus_steps"][1:], local["locus_steps"][1:])
                        self.assertEqual(original["to"], local["to"])
                    else:
                        self.assertEqual(original, local)
        self.assertEqual(pairs, 8)

    def test_segment_restarts_have_one_contract_across_batteries(self):
        def restarts(name):
            manifest = battery.load_manifest(Path(__file__).parent / "battery" / name)
            return {cell.id: cell.d for base in battery.bases(manifest)[0]
                    if base.spec == "node/uplink-segment-loss.yaml"
                    for cell in battery.operator_cells(base, "O4", {}, 2)}

        expected = restarts("D2.yaml")
        self.assertTrue(expected)
        self.assertEqual(restarts("UT6a.yaml"), expected)

    def test_aligned_neighbour_sees_the_first_lost_probe_one_tick_earlier(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/D2.yaml")
        base = next(b for b in battery.bases(manifest)[0] if b.stem == "uplink-segment-loss")
        cell = next(c for c in battery.operator_cells(base, "O4", {}, 2)
                    if c.variant == "crash-subject" and c.anchor == "firing")
        expected = {(e["engine"], e["labels"]["node"]): [t for t, _ in e["locus_steps"]]
                    for e in cell.d["expect"] if "locus_steps" in e}
        self.assertEqual(expected, {
            ("prometheus", "n6"): ["18m", "20m"], ("prometheus", "n7"): ["17m30s", "20m"],
            ("vmalert", "n6"): ["18m30s", "21m"], ("vmalert", "n7"): ["18m", "21m"],
        })

    def test_only_near_peers_change_on_the_prometheus_grid(self):
        import gen

        manifest = battery.load_manifest(Path(__file__).parent / "battery/D2.yaml")
        base = next(b for b in battery.bases(manifest)[0] if b.stem == "uplink-segment-loss.60s")
        cell = next(c for c in battery.operator_cells(base, "O4", {}, 2)
                    if c.variant == "crash-subject" and c.anchor == "tail")
        sc = battery.sim.Scenario.from_dict(cell.d)
        old = "between segment 198.51.100.2 and the others"
        for engine in ("prometheus", "vmalert"):
            rules = gen.RuleSet(None)
            fired, ann = {}, {}
            for e in gen.expectations(sc, rules, engine):
                node = e.labels["node"]
                ticks = range(sc.t0 + 900, sc.t0 + 1651, 30)
                fired[e.alert, e.key] = ticks
                for t in ticks:
                    changed = node in ("n6", "n7") and engine == "prometheus" and t >= sc.t0 + 1350
                    ann[e.alert, e.key, t] = {"locus": f"inside the cluster at {node}" if changed else old}
            self.assertEqual(len(fired), 3)
            self.assertEqual(gen.episode_problems(sc, rules, engine, fired, ann), [])
            for tick in (1320, 1350, 1620):
                a, k = next(key for key in fired if dict(key[1])["node"] == "n6")
                bad = {**ann, (a, k, sc.t0 + tick): {"locus": "wrong"}}
                if engine == "prometheus" or tick == 1620:
                    self.assertTrue(gen.episode_problems(sc, rules, engine, fired, bad))


class PMTUSummaryTest(unittest.TestCase):
    def test_bad_steps_fail_before_label_expansion(self):
        import gen

        entry = {"alert": "NodePathMTUBlackHole", "from": 0, "labels": {"node": []},
                 "annotations": {"summary": "initial"}, "summary_steps": [["1m", "next"]]}
        bad = [None, "1m", {}, [], [None], ["ab"], [["1m"]], [[0, "a", "b"]],
               [["bad", "text"]], [[True, "text"]], [[float("inf"), "text"]], [[0, None]],
               [[0, "  "]], [["1m", "a"], [60, "b"]], [[60, "a"], [30, "b"]]]
        cases = [{"summary_steps": v} for v in bad]
        cases += [{"alert": "NodeLost"}, {"annotations": None}, {"annotations": []},
                  {"annotations": {}}, {"annotations": {"summary": 1}}, {"annotations": {"summary": " "}}]
        for change in cases:
            with self.subTest(change=change):
                sc = battery.sim.Scenario.from_dict({"model": "3.0", "expect": [{**entry, **change}]})
                with self.assertRaisesRegex(battery.sim.SpecError, r"expect\[0\]\.summary_steps"):
                    gen.expectations(sc, gen.RuleSet(None), "prometheus")

    def test_zone_summary_through_last_firing(self):
        import gen

        entry = {"alert": "ZonePartition", "from": 0, "to": ["2m", "4m"],
                 "annotations": {"summary": "100%", "zones": "a ↔ b"},
                 "summary_steps": [["90s", "25%"], ["150s", "0%"]]}
        sc = battery.sim.Scenario.from_dict({"model": "3.0", "expect": [entry]})
        rules = gen.RuleSet(None)
        e, = gen.expectations(sc, rules, "prometheus")
        times = range(sc.t0, sc.t0 + 181, 30)
        fired = {(e.alert, e.key): times}
        ann = {(e.alert, e.key, t): {"zones": "a ↔ b", "summary": value}
               for t, value in zip(times, ["100%"] * 3 + ["25%"] * 2 + ["0%"] * 2)}
        self.assertEqual(gen.episode_problems(sc, rules, "prometheus", fired, ann), [])
        for t in times:
            with self.subTest(t=t):
                wrong = {**ann, (e.alert, e.key, t): {"zones": "a ↔ b", "summary": "stale"}}
                self.assertTrue(gen.episode_problems(sc, rules, "prometheus", fired, wrong))

    def test_exact_counts_through_peer_changes(self):
        import gen

        manifest = battery.load_manifest(Path(__file__).parent / "battery/P20.yaml")
        rules = gen.RuleSet(None)
        changes = {"reboot20m": [(750, 5), (1680, 6)], "reboot5m": [(990, 5), (1020, 6)],
                   "join2": [(780, 8)], "remove-peer": [(990, 5)]}
        base = battery.Base(manifest["base"][0])
        for op in ("O7", "O8"):
            for cell in battery.operator_cells(base, op, {}, 2):
                with self.subTest(cell=cell.id):
                    sc = battery.sim.Scenario.from_dict(cell.d)
                    e, = gen.expectations(sc, rules, "prometheus")
                    times = range(e.frm_hi, e.to + 1, sc.cluster.eval)
                    fired = {(e.alert, e.key): times}
                    ann = {}
                    for t in times:
                        n = 6
                        for change, count in changes[cell.variant]:
                            if t >= sc.t0 + change:
                                n = count
                        ann[e.alert, e.key, t] = {"summary": f"n5: path MTU 1400, fleet 1450, {n} of {n} paths"}
                    self.assertEqual(gen.episode_problems(sc, rules, "prometheus", fired, ann), [])
                    for change, _ in changes[cell.variant]:
                        tick = sc.t0 + change
                        for t, other in ((tick - 30, tick), (tick, tick - 30)):
                            wrong = {**ann, (e.alert, e.key, t): ann[e.alert, e.key, other]}
                            bad = gen.episode_problems(sc, rules, "prometheus", fired, wrong)
                            self.assertEqual(len(bad), 1)
                            self.assertIn(f"differ at {battery.sim.fmt(t - sc.t0)}", bad[0])


class LostCheckerTest(unittest.TestCase):
    def test_only_a_leader_change_before_firing_costs_the_third_checker(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/node.yaml")
        bases, _ = battery.bases(manifest)
        checked = []
        for base in bases:
            if not base.entry.get("lost_checker_on_failover"):
                continue
            for cell in battery.operator_cells(base, "O6", {}, 2):
                with self.subTest(cell=cell.id):
                    owners = [e["labels"]["node"] for e in cell.d["expect"]]
                    if cell.variant == "leader-crash" and cell.anchor == "pending":
                        checked.append(base.res)
                        self.assertEqual(owners, ["n3"])
                        self.assertEqual(cell.d["expect_records"][0]["labels"], {"node": "n3"})
                    else:
                        self.assertEqual(owners, ["n2", "n3"])
        self.assertEqual(sorted(checked), [15, 60])


class StaggerHandoverTest(unittest.TestCase):
    def test_only_the_slow_cluster_ramp_requires_a_group_page(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P13.yaml")
        changed = []
        for base in battery.bases(manifest)[0]:
            if base.spec != "group/cluster-down-zone-blip.yaml":
                continue
            for cell in battery.operator_cells(base, "O11", {}, 2):
                pages = cell.d["expect"]
                normal = battery.widen(base.d, base, cell.slack_late)
                self.assertEqual(pages[:len(normal)], normal)
                if len(pages) == len(normal):
                    self.assertNotIn("handover", cell.d)
                    continue
                changed.append(cell.id)
                self.assertEqual(pages[len(normal):], [{
                    "alert": "NodesUnreachable", "labels": {"scope": "nodes", "severity": "critical"},
                    "engine": engine, "from": "5m", "to": end}
                    for engine, end in (("prometheus", "6m"), ("vmalert", "7m30s"))])
                self.assertEqual(cell.d["handover"], [{"from": "NodesUnreachable", "to": "ClusterNetworkDown",
                                                      "max_gap": "1e", "max_overlap": {"prometheus": "1e", "vmalert": "3e"}}])
        self.assertEqual(changed, ["cluster-down-zone-blip.O11-onset3m"])

    def test_scrape_phase_pins_the_cluster_hold_and_its_owner(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P17c.yaml")
        bases, _ = battery.bases(manifest)
        changed = []
        for base in bases:
            for cell in battery.operator_cells(base, "O9", battery.capabilities(), 2):
                with self.subTest(cell=cell.id):
                    if "expect_records" not in cell.d:
                        self.assertEqual(cell.d["expect"], battery.cell_dict(base, cell.id)["expect"])
                        continue
                    changed.append(cell.id)
                    owners = [r for r in cell.d["expect_records"] if r["record"] == "kconmon:node_degraded_owner:state"]
                    self.assertEqual([(r["engine"], r["value"]) for r in owners],
                                     [("prometheus", 1), ("vmalert", 2)])
                    node, cluster = cell.d["expect"]
                    self.assertEqual((node["engine"], node["labels"]["node"]), ("prometheus", ["n4", "n5", "n6"]))
                    self.assertEqual((cluster["engine"], cluster["alert"]), ("vmalert", "ClusterNetworkDegraded"))
        self.assertEqual(changed, ["degraded-three-lossy.O9-scrapephase7-13"])

    def test_scrape_phase_changes_only_the_early_vm_owner(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P16.yaml")
        bases, _ = battery.bases(manifest)
        changed = []
        for base in bases:
            if not base.entry.get("early_nodes"):
                continue
            for cell in battery.operator_cells(base, "O9", battery.capabilities(), 2):
                with self.subTest(cell=cell.id):
                    before = battery.cell_dict(base, cell.id)["expect"]
                    self.assertEqual(cell.d["expect"][:len(before)], before)
                    extra = cell.d["expect"][len(before):]
                    if extra:
                        changed.append(cell.id)
                        owner, = extra
                        self.assertEqual((owner["engine"], owner["labels"]["node"]), ("vmalert", "n2"))
                        self.assertEqual(cell.d["handover"][0]["max_gap"], "1e")
                    else:
                        self.assertNotIn("handover", cell.d)
        self.assertEqual(changed, ["degraded-cluster-onset-staggered.O9-scrapephase7-13"])

    def test_young_cluster_requires_continuous_coverage(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P16.yaml")
        cells, _, _ = battery.generate(manifest, 2)
        young = [c for c in cells if c.id.endswith(".O10-young6m") and
                 c.id.startswith(("degraded-cluster-", "cluster-chronic-tail.", "cluster-moderate-loss."))]
        self.assertEqual(len(young), 8)
        for cell in young:
            pages = cell.d["expect"]
            self.assertEqual(cell.d["cluster"]["warmup"], "6m")
            early = [a for a in pages if a["alert"] == "NodeNetworkDegraded"]
            if "onset-staggered" in cell.id:
                self.assertEqual({a["engine"] for a in early}, {"prometheus", "vmalert"})
                for a in early:
                    self.assertEqual(a["labels"]["node"], ["n1", "n2", "n3"])
                overlap = {"prometheus": "1e", "vmalert": "2e"} if ".60s." in cell.id else "1e"
                self.assertEqual(cell.d["handover"], [{"from": "NodeNetworkDegraded", "to": "ClusterNetworkDegraded",
                                                       "max_gap": "1e", "max_overlap": overlap}])
            else:
                self.assertEqual(early, [])
                self.assertTrue(all(a["from"] == "10m" for a in pages))

    def test_early_nodes_hand_over_only_in_selected_profiles(self):
        manifest = battery.load_manifest(Path(__file__).parent / "battery/P16.yaml")
        bases, _ = battery.bases(manifest)
        checked = []
        for base in bases:
            if base.spec != "degraded/degraded-cluster-onset-staggered.yaml":
                continue
            for cell in battery.operator_cells(base, "O11", {}, 2):
                with self.subTest(cell=cell.id):
                    before = battery.cell_dict(base, cell.id, slack_late=cell.slack_late)["expect"]
                    self.assertEqual(cell.d["expect"][:len(before)], before)
                    if cell.variant != "onset3m":
                        self.assertEqual(cell.d["expect"], before)
                        self.assertNotIn("handover", cell.d)
                        continue
                    checked.append(cell.id)
                    pages = cell.d["expect"][len(before):]
                    if not base.profile:
                        self.assertEqual([(e["engine"], e["labels"]["node"]) for e in pages], [
                            ("prometheus", "n1"), ("vmalert", "n1"), ("vmalert", ["n2", "n4"])])
                        self.assertEqual(len(cell.d["handover"]), 1)
                        continue
                    self.assertEqual([(e["engine"], e["alert"], e["labels"]["node"], e["from"], e["to"])
                                      for e in pages], [
                        ("vmalert", "NodeNetworkDegraded", "n1", "13m", "17m"),
                        ("vmalert", "NodeNetworkDegraded", ["n2", "n4"], "14m", "17m")])
                    self.assertEqual(cell.d["handover"], [{"from": "NodeNetworkDegraded",
                        "to": "ClusterNetworkDegraded", "max_gap": "1e", "max_overlap": "7e"}])
        self.assertEqual(len(checked), 2)


if __name__ == "__main__":
    unittest.main()

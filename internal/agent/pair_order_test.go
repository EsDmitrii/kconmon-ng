package agent

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus"
)

// familyValues is every series of one family as "label=value,..." (labels sorted) -> sample value.
func familyValues(t *testing.T, reg *prometheus.Registry, family string) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, m := range f.GetMetric() {
			var parts []string
			for _, lp := range m.GetLabel() {
				parts = append(parts, lp.GetName()+"="+lp.GetValue())
			}
			sort.Strings(parts)
			out[strings.Join(parts, ",")] = m.GetGauge().GetValue()
		}
	}
	return out
}

func pairKey(src, dst, srcZone, dstZone string) string {
	return fmt.Sprintf("destination_node=%s,destination_zone=%s,source_node=%s,source_zone=%s", dst, dstZone, src, srcZone)
}

func zoneKey(srcZone, dstZone string) string {
	return fmt.Sprintf("destination_zone=%s,source_zone=%s", dstZone, srcZone)
}

func newOrderAgent(node, zone string) (*Agent, *prometheus.Registry) {
	reg := prometheus.NewRegistry()
	m := metrics.NewPrometheusMetrics("kconmon_ng", reg)
	src := checker.Target{AgentID: "id-" + node, NodeName: node, Zone: zone}
	return &Agent{
		metrics:   m,
		scheduler: NewScheduler(src, NewResultHandler(m, src)),
		info:      model.AgentInfo{ID: "id-" + node, NodeName: node, Zone: zone},
		checkers:  map[model.CheckType]checker.Checker{model.CheckTCP: nil, model.CheckICMP: nil},
	}, reg
}

/*
TestPairOrder is the agent's half of the pair identity (card pair-identity, step I0): beside each pair
it probes, the agent exports pair_order, 1 when its own node name sorts before the peer's in byte
order, and zone_pair_order, the same for the zones. Each row installs peer lists through applyPeers,
as the controller's updates do, and reads both families back.
*/
func TestPairOrder(t *testing.T) {
	type peer struct{ node, zone string }
	cases := []struct {
		name          string
		node, zone    string
		updates       [][]peer
		adopt         string // a zone this agent adopts before the last update
		wantPairs     map[string]float64
		wantZonePairs map[string]float64
	}{
		{
			name: "own name first", node: "n3", zone: "z1",
			updates:       [][]peer{{{"n6", "z2"}}},
			wantPairs:     map[string]float64{pairKey("n3", "n6", "z1", "z2"): 1},
			wantZonePairs: map[string]float64{zoneKey("z1", "z2"): 1},
		},
		{
			name: "own name second", node: "n6", zone: "z2",
			updates:       [][]peer{{{"n3", "z1"}}},
			wantPairs:     map[string]float64{pairKey("n6", "n3", "z2", "z1"): 0},
			wantZonePairs: map[string]float64{zoneKey("z2", "z1"): 0},
		},
		{
			name: "byte order, not numeric or case-folded", node: "n10", zone: "Zone-b",
			updates: [][]peer{{{"n9", "zone-a"}, {"n1", "Zone-a"}}},
			wantPairs: map[string]float64{
				pairKey("n10", "n9", "Zone-b", "zone-a"): 1,
				pairKey("n10", "n1", "Zone-b", "Zone-a"): 0,
			},
			wantZonePairs: map[string]float64{zoneKey("Zone-b", "zone-a"): 1, zoneKey("Zone-b", "Zone-a"): 0},
		},
		{
			name: "one zone: the zone pair has no first", node: "a", zone: "z1",
			updates:       [][]peer{{{"b", "z1"}}},
			wantPairs:     map[string]float64{pairKey("a", "b", "z1", "z1"): 1},
			wantZonePairs: map[string]float64{zoneKey("z1", "z1"): 0},
		},
		{
			name: "no zones", node: "b", zone: "",
			updates:       [][]peer{{{"a", ""}, {"c", "z1"}}},
			wantPairs:     map[string]float64{pairKey("b", "a", "", ""): 0, pairKey("b", "c", "", "z1"): 1},
			wantZonePairs: map[string]float64{zoneKey("", ""): 0, zoneKey("", "z1"): 1},
		},
		{
			name: "a departed peer's order goes, its zone pair stays", node: "n3", zone: "z1",
			updates:       [][]peer{{{"n6", "z2"}, {"n1", "z1"}}, {{"n1", "z1"}}},
			wantPairs:     map[string]float64{pairKey("n3", "n1", "z1", "z1"): 0},
			wantZonePairs: map[string]float64{zoneKey("z1", "z2"): 1, zoneKey("z1", "z1"): 0},
		},
		{
			name: "a peer that changed zone carries the new one", node: "n3", zone: "z2",
			updates:       [][]peer{{{"n6", "z1"}}, {{"n6", "z3"}}},
			wantPairs:     map[string]float64{pairKey("n3", "n6", "z2", "z3"): 1},
			wantZonePairs: map[string]float64{zoneKey("z2", "z1"): 0, zoneKey("z2", "z3"): 1},
		},
		{
			name: "this agent changed zone", node: "n6", zone: "z1",
			updates: [][]peer{{{"n3", "z2"}}, {{"n3", "z2"}}}, adopt: "z3",
			wantPairs:     map[string]float64{pairKey("n6", "n3", "z3", "z2"): 0},
			wantZonePairs: map[string]float64{zoneKey("z1", "z2"): 1, zoneKey("z3", "z2"): 0},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, reg := newOrderAgent(tc.node, tc.zone)
			for i, update := range tc.updates {
				if i == len(tc.updates)-1 && tc.adopt != "" {
					a.adoptZone(tc.adopt)
				}
				var peers []checker.Target
				for _, p := range update {
					peers = append(peers, checker.Target{AgentID: "id-" + p.node, NodeName: p.node, Zone: p.zone})
				}
				a.applyPeers(peers)
			}
			if got := familyValues(t, reg, "kconmon_ng_pair_order"); !maps.Equal(got, tc.wantPairs) {
				t.Errorf("pair_order:\n got %v\nwant %v", got, tc.wantPairs)
			}
			if got := familyValues(t, reg, "kconmon_ng_zone_pair_order"); !maps.Equal(got, tc.wantZonePairs) {
				t.Errorf("zone_pair_order:\n got %v\nwant %v", got, tc.wantZonePairs)
			}
		})
	}
}

// The chart's valve keeps pair_order at counters-only and drops it at zone-only with every other
// series naming a destination node; zone_pair_order survives every mode.
func TestPairOrderThroughTheValve(t *testing.T) {
	a, reg := newOrderAgent("n3", "z1")
	a.applyPeers([]checker.Target{{AgentID: "id-n6", NodeName: "n6", Zone: "z2"}})
	all := gatherSeries(t, reg)
	order := where(all, func(s exportedSeries) bool {
		return s.name == "kconmon_ng_pair_order" || s.name == "kconmon_ng_zone_pair_order"
	})
	if len(order) != 2 {
		t.Fatalf("want one pair_order and one zone_pair_order series, got %d:%s", len(order), byFamily(order))
	}
	valve := chartValve(t, "kconmon_ng")
	names := func(series []exportedSeries) []string {
		out := make([]string, 0, len(series))
		for _, s := range series {
			out = append(out, s.name)
		}
		slices.Sort(out)
		return out
	}
	want := map[string][]string{
		"counters-only": {"kconmon_ng_pair_order", "kconmon_ng_zone_pair_order"},
		"zone-only":     {"kconmon_ng_zone_pair_order"},
	}
	for mode, w := range want {
		if got := names(scrape(order, valve[mode])); !slices.Equal(got, w) {
			t.Errorf("%s keeps %v, want %v", mode, got, w)
		}
	}
}

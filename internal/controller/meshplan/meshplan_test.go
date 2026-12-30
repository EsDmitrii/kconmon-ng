package meshplan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// goldenPath is written by hack/alert-sim/plan_golden.py from the simulator's plan; test_sim.py checks
// the simulator against the same file.
const goldenPath = "../../../hack/alert-sim/testdata/sparse-plan-30.json"

func sparseCfg(probersPerNode, autoThreshold int) config.TopologyConfig {
	return config.TopologyConfig{
		Mode: config.TopologyModeSparse,
		Sparse: config.SparseTopologyConfig{
			ProbersPerNode: probersPerNode,
			AutoThreshold:  autoThreshold,
		},
	}
}

func agent(id, node, zone string) model.AgentInfo {
	return model.AgentInfo{ID: id, NodeName: node, Zone: zone, PodIP: "10.0.0.1"}
}

// fleetAgents gives every node one agent whose ID does not sort like the node name.
func fleetAgents(nodes []string, zones map[string]string) []model.AgentInfo {
	agents := make([]model.AgentInfo, 0, len(nodes))
	for i, n := range nodes {
		agents = append(agents, agent(model.AgentID(n, fmt.Sprintf("kconmon-ng-agent-%05d", (len(nodes)-i)*7919%100000)), n, zones[n]))
	}
	return agents
}

// nodeView turns a Plan back into node names, the unit the plan is made of.
func nodeView(t *testing.T, plan Plan, agents []model.AgentInfo) map[string][]string {
	t.Helper()
	nodeOf := map[string]string{}
	for _, a := range agents {
		nodeOf[a.ID] = a.NodeName
	}
	out := map[string][]string{}
	for id, peers := range plan {
		set := map[string]bool{}
		for _, p := range peers {
			set[nodeOf[p]] = true
		}
		list := make([]string, 0, len(set))
		for n := range set {
			list = append(list, n)
		}
		sort.Strings(list)
		if prev, ok := out[nodeOf[id]]; ok && !reflect.DeepEqual(prev, list) {
			t.Fatalf("two agents of node %s probe different nodes: %v and %v", nodeOf[id], prev, list)
		}
		out[nodeOf[id]] = list
	}
	return out
}

func nNames(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "n" + strconv.Itoa(i+1)
	}
	return out
}

// realisticNames mirrors plan_golden.py: three control-plane nodes, then workers over three racks.
func realisticNames(n int) []string {
	out := []string{}
	for i := 1; i <= min(n, 3); i++ {
		out = append(out, fmt.Sprintf("control-plane-%02d", i))
	}
	for j := 0; len(out) < n; j++ {
		out = append(out, fmt.Sprintf("worker-%c-%02d", "abc"[j%3], j/3+1))
	}
	return out
}

// threeZones spreads the nodes over three zones in creation-order blocks.
func threeZones(nodes []string) map[string]string {
	size := (len(nodes) + 2) / 3
	out := map[string]string{}
	for i, n := range nodes {
		out[n] = fmt.Sprintf("z%d", i/size+1)
	}
	return out
}

type golden struct {
	RingKeys []struct {
		Salt int    `json:"salt"`
		Name string `json:"name"`
		Key  string `json:"key"`
	} `json:"ringKeys"`
	Cases []struct {
		Name           string              `json:"name"`
		ProbersPerNode int                 `json:"probersPerNode"`
		Salts          int                 `json:"salts"`
		Nodes          []string            `json:"nodes"`
		Zones          map[string]string   `json:"zones"`
		Shape          string              `json:"shape"`
		Salt           *int                `json:"salt"`
		Repairs        [][2]string         `json:"repairs"`
		Plan           map[string][]string `json:"plan"`
	} `json:"cases"`
}

func readGolden(t *testing.T) golden {
	t.Helper()
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read the simulator's golden plans: %v", err)
	}
	var g golden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("parse %s: %v", goldenPath, err)
	}
	if len(g.Cases) == 0 || len(g.RingKeys) == 0 {
		t.Fatalf("%s holds no cases", goldenPath)
	}
	return g
}

func TestRingKeyIsTheSimulatorsFunction(t *testing.T) {
	for _, k := range readGolden(t).RingKeys {
		want, err := strconv.ParseUint(strings.TrimPrefix(k.Key, "0x"), 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		if got := ringKey(k.Salt, k.Name); got != want {
			t.Errorf("ringKey(%d, %q) = %#016x, want %#016x", k.Salt, k.Name, got, want)
		}
	}
}

// TestPlanIsTheSimulatorsPlan pins meshplan to hack/alert-sim byte for byte: the same nodes, zones,
// probersPerNode and salt budget give the same edges, the same second salt and the same repairs, so
// backtests and simulations describe what the controller does.
func TestPlanIsTheSimulatorsPlan(t *testing.T) {
	shapes := map[string]int{}
	for _, c := range readGolden(t).Cases {
		t.Run(c.Name, func(t *testing.T) {
			names := slices.Sorted(slices.Values(c.Nodes))
			zones := make([]string, len(names))
			for i, n := range names {
				zones[i] = c.Zones[n]
			}
			np := planNodes(names, zones, c.ProbersPerNode, c.Salts)
			got := map[string][]string{}
			for u, peers := range np.peers {
				list := []string{}
				for _, v := range peers {
					list = append(list, names[v])
				}
				got[names[u]] = list
			}
			if !reflect.DeepEqual(got, c.Plan) {
				t.Fatalf("plan differs from the simulator's:\n got %v\nwant %v", got, c.Plan)
			}
			wantSalt := 0
			if c.Salt != nil {
				wantSalt = *c.Salt
			}
			if string(np.shape) != c.Shape || np.salt != wantSalt {
				t.Errorf("shape %s salt %d, the simulator's %s salt %d", np.shape, np.salt, c.Shape, wantSalt)
			}
			repairs := make([][2]string, 0, len(np.repairs))
			for _, r := range np.repairs {
				repairs = append(repairs, [2]string{names[r[0]], names[r[1]]})
			}
			if !reflect.DeepEqual(repairs, append([][2]string{}, c.Repairs...)) {
				t.Errorf("repairs %v, the simulator's %v", repairs, c.Repairs)
			}
			shapes[c.Shape]++

			agents := fleetAgents(c.Nodes, c.Zones)
			if view := nodeView(t, build(agents, c.ProbersPerNode, c.Salts), agents); !reflect.DeepEqual(view, c.Plan) {
				t.Fatalf("Build over agents planned\n %v\nthe simulator\n %v", view, c.Plan)
			}
		})
	}
	for _, s := range []string{"full-mesh", "salted", "ring", "fallback"} {
		if shapes[s] == 0 {
			t.Errorf("the golden has no %s case", s)
		}
	}
}

type degreeFleet struct {
	name   string
	nodes  []string
	zones  map[string]string
	probes int
}

func degreeFleets() []degreeFleet {
	var out []degreeFleet
	for _, n := range []int{5, 20, 68, 125} {
		for _, names := range []struct {
			kind string
			list []string
		}{{"n", nNames(n)}, {"realistic", realisticNames(n)}} {
			out = append(out,
				degreeFleet{fmt.Sprintf("%s-%d", names.kind, n), names.list, nil, 4},
				degreeFleet{fmt.Sprintf("%s-%d-zones", names.kind, n), names.list, threeZones(names.list), 4})
		}
	}
	return out
}

func degrees(plan map[string][]string) (in, out map[string]int) {
	in, out = map[string]int{}, map[string]int{}
	for src, peers := range plan {
		out[src] = len(peers)
		for _, dst := range peers {
			in[dst]++
		}
	}
	return in, out
}

// TestEveryNodeHasProbersPerNodeCheckersAndTargets is the spec 3.3 distribution test: two permutations
// with probersPerNode/2 successors each give every node exactly probersPerNode targets and as many
// independent probers; zone repair only ever adds.
func TestEveryNodeHasProbersPerNodeCheckersAndTargets(t *testing.T) {
	for _, f := range degreeFleets() {
		t.Run(f.name, func(t *testing.T) {
			agents := fleetAgents(f.nodes, f.zones)
			plan := nodeView(t, Build(agents, sparseCfg(f.probes, 0)), agents)
			in, out := degrees(plan)
			want := min(f.probes, len(f.nodes)-1)
			for _, n := range f.nodes {
				if out[n] < want || in[n] < want {
					t.Errorf("%s: %d targets, %d probers, want at least %d of each", n, out[n], in[n], want)
				}
				if f.zones == nil && (out[n] != want || in[n] != want) {
					t.Errorf("%s: %d targets, %d probers, want exactly %d without zones", n, out[n], in[n], want)
				}
			}
		})
	}
}

// TestNoNodeIsProbedOnlyByItsLexicalNeighbours: 2.5.2 ordered the ring by name, so in a fleet without
// zone chords a node's probers were exactly its lexical predecessors — the rack or segment that fails
// with it.
func TestNoNodeIsProbedOnlyByItsLexicalNeighbours(t *testing.T) {
	for _, f := range degreeFleets() {
		k := f.probes / 2
		if len(f.nodes)-1 <= 2*k {
			continue // the neighbourhood is the whole fleet
		}
		t.Run(f.name, func(t *testing.T) {
			agents := fleetAgents(f.nodes, f.zones)
			plan := nodeView(t, Build(agents, sparseCfg(f.probes, 0)), agents)
			sorted := slices.Sorted(slices.Values(f.nodes))
			pos := map[string]int{}
			for i, n := range sorted {
				pos[n] = i
			}
			probers := map[string][]string{}
			for src, peers := range plan {
				for _, dst := range peers {
					probers[dst] = append(probers[dst], src)
				}
			}
			for _, n := range f.nodes {
				foreign := 0
				for _, p := range probers[n] {
					d := (pos[p] - pos[n] + len(sorted)) % len(sorted)
					if d > k && d < len(sorted)-k {
						foreign++
					}
				}
				if foreign == 0 {
					t.Errorf("%s is probed only by its lexical neighbours %v", n, probers[n])
				}
			}
		})
	}
}

// TestPlanIsStableWhenANodeTurnsLost: a lost node stays in the plan input (T3.4), so the plan its
// peers probe by does not move when the agent goes silent, and neither does anyone else's.
func TestPlanIsStableWhenANodeTurnsLost(t *testing.T) {
	for _, f := range degreeFleets() {
		t.Run(f.name, func(t *testing.T) {
			agents := fleetAgents(f.nodes, f.zones)
			before := Build(agents, sparseCfg(f.probes, 0))
			lost := slices.Clone(agents)
			lost[len(lost)/2].Lost = true
			if after := Build(lost, sparseCfg(f.probes, 0)); !reflect.DeepEqual(before, after) {
				t.Fatalf("plan moved when %s turned lost", lost[len(lost)/2].NodeName)
			}
		})
	}
}

func TestEveryOrderedZonePairIsProbed(t *testing.T) {
	nodes := realisticNames(20)
	witness := map[string]string{}
	for _, n := range nodes {
		witness[n] = "zone-c"
	}
	witness[nodes[0]], witness[nodes[1]] = "zone-a", "zone-b"
	for _, tc := range []struct {
		name  string
		zones map[string]string
	}{{"three zones", threeZones(nodes)}, {"two single-node zones", witness}} {
		t.Run(tc.name, func(t *testing.T) {
			agents := fleetAgents(nodes, tc.zones)
			assertZonePairsCovered(t, tc.name, agents, Build(agents, sparseCfg(4, 0)))
		})
	}
}

// TestNodeSharedByTwoAgents: during a rolling-restart overlap (the registry without presence) a node
// has two agents. The plan stays per node: both probe the node's targets, and both are probed.
func TestNodeSharedByTwoAgents(t *testing.T) {
	nodes := nNames(12)
	agents := fleetAgents(nodes, nil)
	single := nodeView(t, Build(agents, sparseCfg(4, 0)), agents)
	agents = append(agents, agent("n5-new", "n5", ""))
	plan := Build(agents, sparseCfg(4, 0))
	if got := nodeView(t, plan, agents); !reflect.DeepEqual(got, single) {
		t.Fatalf("a second agent on n5 changed the node plan:\n got %v\nwant %v", got, single)
	}
	old := agents[4].ID // n5's first agent
	if !reflect.DeepEqual(plan["n5-new"], plan[old]) {
		t.Fatalf("the two agents of n5 probe %v and %v", plan["n5-new"], plan[old])
	}
	for src, peers := range plan {
		if slices.Contains(peers, old) != slices.Contains(peers, "n5-new") {
			t.Fatalf("%s probes only one of n5's agents: %v", src, peers)
		}
	}
}

func TestBuildFullModeReturnsNil(t *testing.T) {
	agents := []model.AgentInfo{agent("a", "n1", "z1"), agent("b", "n2", "z2")}
	for _, mode := range []string{"", "full", "Full"} {
		cfg := config.TopologyConfig{Mode: mode}
		if p := Build(agents, cfg); p != nil {
			t.Errorf("mode %q: Build returned a plan, want nil (full mesh)", mode)
		}
	}
}

func TestBuildBelowAutoThresholdReturnsNil(t *testing.T) {
	agents := []model.AgentInfo{agent("a", "n1", "z1"), agent("b", "n2", "z1"), agent("c", "n3", "z2")}
	// Threshold ABOVE the fleet size: full mesh wins.
	if p := Build(agents, sparseCfg(4, len(agents)+1)); p != nil {
		t.Fatalf("N < autoThreshold must degrade to full mesh (nil), got %v", p)
	}
	// "Smaller than" is strict: N == autoThreshold plans sparse.
	if p := Build(agents, sparseCfg(4, len(agents))); p == nil {
		t.Fatal("N == autoThreshold must stay sparse, got nil")
	}
}

func TestBuildSingleAgentHasEmptyEntry(t *testing.T) {
	got := Build([]model.AgentInfo{agent("only", "n1", "z1")}, sparseCfg(4, 0))
	if got == nil {
		t.Fatal("sparse plan for one agent must not be nil (nil means full mesh)")
	}
	peers, ok := got["only"]
	if !ok || len(peers) != 0 {
		t.Fatalf("single agent must have an entry with no peers, got %v", got)
	}
	if p := Build(nil, sparseCfg(4, 0)); p == nil || len(p) != 0 {
		t.Fatalf("an empty fleet planned %v, want an empty sparse plan", p)
	}
}

// A hand-built config without the key plans with the default, not with one prober per node.
func TestBuildUnsetProbersPerNodeIsTheDefault(t *testing.T) {
	agents := fleetAgents(nNames(20), nil)
	if got, want := Build(agents, sparseCfg(0, 0)), Build(agents, sparseCfg(config.DefaultProbersPerNode, 0)); !reflect.DeepEqual(got, want) {
		t.Fatalf("probersPerNode 0 planned %v, want the default's %v", got, want)
	}
}

// An odd probersPerNode never reaches Build through validation; it still must not plan a self-probe.
func TestOddProbersNeverProbeThemselves(t *testing.T) {
	for _, probers := range []int{1, 3} {
		for n := 1; n <= 6; n++ {
			np := planNodes(nNames(n), nil, probers, 0)
			for u, peers := range np.peers {
				if slices.Contains(peers, int32(u)) {
					t.Fatalf("probers %d, %d nodes: node %d probes itself (%s)", probers, n, u, np.shape)
				}
			}
		}
	}
}

// TestFallbackWarnsOncePerFleet: a failed search is worth one WARN, not one per 5s refresh. Only k <= 2
// searches; the controller's budget has never failed on a real fleet, so the test forces it.
func TestFallbackWarnsOncePerFleet(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	resetFallbackWarning()

	twelve := fleetAgents(nNames(12), nil)
	for range 3 {
		build(twelve, 4, 0)
	}
	if n := strings.Count(buf.String(), "level=WARN"); n != 1 {
		t.Fatalf("3 builds of one fallback fleet logged %d WARN lines, want 1:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "probersPerNode=4") || !strings.Contains(buf.String(), "nodes=12") {
		t.Errorf("the WARN does not name the fleet: %s", buf.String())
	}
	Build(fleetAgents(nNames(20), nil), sparseCfg(4, 0))
	build(fleetAgents(nNames(10), nil), 4, 0)
	build(twelve, 4, 0)
	if n := strings.Count(buf.String(), "level=WARN"); n != 3 {
		t.Fatalf("two more fallback fleets logged %d WARN lines in all, want 3:\n%s", n, buf.String())
	}
}

// TestAboveFourProbersIsOneRingWithoutAWarning: k > 2 builds the ring of permutation 0 directly. It is
// the plan by design, so it costs no search and says nothing.
func TestAboveFourProbersIsOneRingWithoutAWarning(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	resetFallbackWarning()

	for _, probers := range []int{6, 8, 16} {
		names := realisticNames(68)
		np := planNodes(slices.Sorted(slices.Values(names)), nil, probers, maxSalts)
		if np.shape != shapeRing || np.salt != 0 {
			t.Fatalf("probersPerNode %d planned %s (salt %d), want the ring", probers, np.shape, np.salt)
		}
		if again := planNodes(slices.Sorted(slices.Values(names)), nil, probers, 0); !reflect.DeepEqual(again, np) {
			t.Fatalf("probersPerNode %d: the salt budget changed the ring", probers)
		}
		agents := fleetAgents(names, nil)
		in, out := degrees(nodeView(t, Build(agents, sparseCfg(probers, 0)), agents))
		for _, n := range names {
			if in[n] != probers || out[n] != probers {
				t.Fatalf("probersPerNode %d: %s has %d targets and %d probers", probers, n, out[n], in[n])
			}
		}
	}
	if out := buf.String(); out != "" {
		t.Errorf("the ring logged:\n%s", out)
	}
}

// randomFleet builds n agents spread over zoneCount zones. IDs are decoupled from the node-name
// order, and one zone is sometimes the empty string, because agents without a resolvable zone are
// a real fleet shape, not an error.
func randomFleet(rng *rand.Rand, n, zoneCount int) []model.AgentInfo {
	zones := make([]string, zoneCount)
	for z := range zones {
		zones[z] = fmt.Sprintf("zone-%d", z)
	}
	if zoneCount > 1 && rng.Intn(4) == 0 {
		zones[0] = ""
	}
	agents := make([]model.AgentInfo, 0, n)
	for i := range n {
		agents = append(agents, model.AgentInfo{
			// Random infix decorrelates the ID order from the node order.
			ID:       fmt.Sprintf("id-%08x-%d", rng.Uint32(), i),
			NodeName: fmt.Sprintf("node-%08x-%d", rng.Uint32(), i),
			Zone:     zones[rng.Intn(zoneCount)],
			PodIP:    "10.0.0.1",
		})
	}
	return agents
}

/*
TestPlanProperties is the property suite over random fleets (sizes 2..300, 1..8 zones, probersPerNode
2..6, seeded): (a) the directed probe graph is strongly connected; (b) every agent has at least
min(probersPerNode, N-1) targets and as many probers; (c) every ordered zone pair with agents on both
sides has at least one planned probe; (d) the plan is a pure function of the agent SET — permuting
the input changes nothing; (e) a threshold above the fleet size degrades the plan to full mesh (nil).
*/
func TestPlanProperties(t *testing.T) {
	for seed := range int64(40) {
		rng := rand.New(rand.NewSource(seed))
		n := 2 + rng.Intn(299)
		zoneCount := 1 + rng.Intn(8)
		probers := []int{2, 4, 4, 6}[rng.Intn(4)]
		agents := randomFleet(rng, n, zoneCount)
		cfg := sparseCfg(probers, 0)

		plan := Build(agents, cfg)
		if plan == nil {
			t.Fatalf("seed %d: sparse plan is nil", seed)
		}
		name := fmt.Sprintf("seed=%d n=%d zones=%d probers=%d", seed, n, zoneCount, probers)

		assertPlanIsWellFormed(t, name, agents, plan)
		assertStronglyConnected(t, name, agents, plan)
		assertDegrees(t, name, agents, plan, min(probers, n-1))
		assertZonePairsCovered(t, name, agents, plan)

		// (d) determinism: same agent set in another order is the same plan, entry for entry.
		shuffled := slices.Clone(agents)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if again := Build(shuffled, cfg); !reflect.DeepEqual(plan, again) {
			t.Fatalf("%s: plan differs after permuting the input", name)
		}

		// (e) the auto-threshold floor.
		if p := Build(agents, sparseCfg(probers, n+1)); p != nil {
			t.Fatalf("%s: N < autoThreshold must return nil", name)
		}
	}
}

// assertPlanIsWellFormed: every agent has an entry, every target exists, no self-probes, no
// duplicates, and each list is sorted (the sort is part of the determinism contract).
func assertPlanIsWellFormed(t *testing.T, name string, agents []model.AgentInfo, plan Plan) {
	t.Helper()
	known := map[string]bool{}
	for _, a := range agents {
		known[a.ID] = true
	}
	if len(plan) != len(agents) {
		t.Fatalf("%s: plan has %d entries for %d agents", name, len(plan), len(agents))
	}
	for src, peers := range plan {
		if !known[src] {
			t.Fatalf("%s: plan entry for unknown agent %s", name, src)
		}
		if !sort.StringsAreSorted(peers) {
			t.Fatalf("%s: peers of %s are not sorted: %v", name, src, peers)
		}
		seen := map[string]bool{}
		for _, dst := range peers {
			if dst == src {
				t.Fatalf("%s: %s probes itself", name, src)
			}
			if !known[dst] {
				t.Fatalf("%s: %s probes unknown agent %s", name, src, dst)
			}
			if seen[dst] {
				t.Fatalf("%s: %s probes %s twice", name, src, dst)
			}
			seen[dst] = true
		}
	}
}

// assertStronglyConnected checks reachability in both edge directions from one agent, which for a
// directed graph is equivalent to strong connectivity.
func assertStronglyConnected(t *testing.T, name string, agents []model.AgentInfo, plan Plan) {
	t.Helper()
	if len(agents) == 0 {
		return
	}
	reverse := map[string][]string{}
	for src, peers := range plan {
		for _, dst := range peers {
			reverse[dst] = append(reverse[dst], src)
		}
	}
	forwardFrom := func(start string, adj func(string) []string) int {
		visited := map[string]bool{start: true}
		queue := []string{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, next := range adj(cur) {
				if !visited[next] {
					visited[next] = true
					queue = append(queue, next)
				}
			}
		}
		return len(visited)
	}
	start := agents[0].ID
	if got := forwardFrom(start, func(id string) []string { return plan[id] }); got != len(agents) {
		t.Fatalf("%s: only %d of %d agents reachable from %s", name, got, len(agents), start)
	}
	if got := forwardFrom(start, func(id string) []string { return reverse[id] }); got != len(agents) {
		t.Fatalf("%s: only %d of %d agents reach %s", name, got, len(agents), start)
	}
}

func assertDegrees(t *testing.T, name string, agents []model.AgentInfo, plan Plan, want int) {
	t.Helper()
	in := map[string]int{}
	for _, peers := range plan {
		for _, dst := range peers {
			in[dst]++
		}
	}
	for _, a := range agents {
		if len(plan[a.ID]) < want || in[a.ID] < want {
			t.Fatalf("%s: %s has %d targets and %d probers, want at least %d", name, a.ID, len(plan[a.ID]), in[a.ID], want)
		}
	}
}

func assertZonePairsCovered(t *testing.T, name string, agents []model.AgentInfo, plan Plan) {
	t.Helper()
	zoneOf := map[string]string{}
	zones := map[string]bool{}
	for _, a := range agents {
		zoneOf[a.ID] = a.Zone
		zones[a.Zone] = true
	}
	covered := map[[2]string]bool{}
	for src, peers := range plan {
		for _, dst := range peers {
			covered[[2]string{zoneOf[src], zoneOf[dst]}] = true
		}
	}
	for z1 := range zones {
		for z2 := range zones {
			if z1 == z2 {
				continue
			}
			if !covered[[2]string{z1, z2}] {
				t.Fatalf("%s: ordered zone pair (%q -> %q) has no planned probe", name, z1, z2)
			}
		}
	}
}

// BenchmarkBuild150 is the largest fleet the spec plans for, on the default probersPerNode: Build runs
// on every registration and on every peer refresh whose input changed.
func BenchmarkBuild150(b *testing.B) {
	nodes := realisticNames(150)
	agents := fleetAgents(nodes, threeZones(nodes))
	cfg := sparseCfg(config.DefaultProbersPerNode, 0)
	b.ReportAllocs()
	for b.Loop() {
		if Build(agents, cfg) == nil {
			b.Fatal("nil plan")
		}
	}
}

// BenchmarkBuild150Ring is the same fleet above four probers: one hashed ring, no salt search.
func BenchmarkBuild150Ring(b *testing.B) {
	nodes := realisticNames(150)
	agents := fleetAgents(nodes, threeZones(nodes))
	cfg := sparseCfg(8, 0)
	b.ReportAllocs()
	for b.Loop() {
		if Build(agents, cfg) == nil {
			b.Fatal("nil plan")
		}
	}
}

func BenchmarkBuild1000(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	agents := randomFleet(rng, 1000, 6)
	cfg := sparseCfg(config.DefaultProbersPerNode, 0)
	b.ReportAllocs()
	for b.Loop() {
		if Build(agents, cfg) == nil {
			b.Fatal("nil plan")
		}
	}
}

// An external agent is planned by its ID, whatever node name it registered with: one named like a
// cluster node is not merged into that node's entry (which would list both agents to the node's
// probers and give the host the node's targets), and its name moves nothing.
func TestAnExternalAgentNamedLikeANodeIsPlannedApart(t *testing.T) {
	nodes := nNames(12)
	agents := fleetAgents(nodes, nil)
	host := func(node string) model.AgentInfo {
		a := agent("edge-host", node, "")
		a.Labels = map[string]string{model.LabelExternal: "true"}
		return a
	}
	named := Build(append(slices.Clone(agents), host("n5")), sparseCfg(4, 0))
	elsewhere := Build(append(slices.Clone(agents), host("edge-host")), sparseCfg(4, 0))
	if !reflect.DeepEqual(named, elsewhere) {
		t.Fatalf("the host's node name changed the plan:\n named %v\n elsewhere %v", named, elsewhere)
	}
	n5 := agents[4].ID
	if reflect.DeepEqual(named["edge-host"], named[n5]) {
		t.Errorf("the host and n5's agent probe the same peers %v", named[n5])
	}
	for id, peers := range named {
		if len(peers) != 4 {
			t.Errorf("%s probes %v, want 4 peers", id, peers)
		}
	}
}

/*
Package meshplan plans the sparse probe mesh: which peers each agent probes when the fleet is too
large for every agent to probe every other.

The plan is made of nodes, not agents, and is the function hack/alert-sim calls sparse_plan_30, so
simulations and backtests describe what the controller does (a shared golden file pins the two):

 1. Fleets of at most probersPerNode nodes are full mesh.
 2. Permutation s orders the node names by ringKey(s, name), ties by name. With k = probersPerNode/2
    at most 2, each node probes its k successors in permutation 0 and in the first permutation
    s = 1..maxSalts whose edges are all distinct from permutation 0's. Every node then has exactly
    probersPerNode targets and probersPerNode probers, and since the order is a hash of the name, the
    nodes of one rack or segment are not left probing only each other, as a ring sorted by name did.
 3. With k above 2 the plan is permutation 0 with successors 1..2k, without a search: a salt is
    edge-disjoint with a probability of about e^-(k*k), so 2000 of them almost never find one. The
    same ring is the fallback when a search fails; the degree holds, only the independence of the two
    halves is lost.
 4. Every ordered pair of zones without an edge gets one, from the source zone's node with the lowest
    ringKey(0) to the target zone's: zone-level alerting reads cross-zone pairs.

Everything is a pure function of the node set, the zones and the config: no randomness, no
map-iteration dependence, so controller replicas agree on the plan and a re-run after a restart is
identical. A lost node stays in the input, so its going silent moves nothing. An external agent is a
node of its own, named by its ID (externalKey), so a host named like a cluster node is never planned
as part of it.
*/
package meshplan

import (
	"cmp"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// Plan maps an agent ID to the sorted IDs of the peers it probes. A nil Plan means full mesh —
// consumers skip filtering entirely, which pins pre-M10 behavior byte for byte. A Plan is never
// mutated after Build returns, so it is safe to share across goroutines read-only.
type Plan map[string][]string

// maxSalts bounds the search for the second permutation, as in the simulator.
const maxSalts = 2000

// Build computes the probe plan for the fleet. It returns nil — full mesh — unless the mode is
// sparse AND the fleet is not below the autoThreshold floor (fleets SMALLER than the threshold
// keep full mesh: they lose nothing by probing everyone).
func Build(agents []model.AgentInfo, cfg config.TopologyConfig) Plan {
	if !strings.EqualFold(cfg.Mode, config.TopologyModeSparse) {
		return nil
	}
	if cfg.Sparse.AutoThreshold > 0 && len(agents) < cfg.Sparse.AutoThreshold {
		return nil
	}
	probers := cfg.Sparse.ProbersPerNode
	if probers <= 0 {
		probers = config.DefaultProbersPerNode
	}
	return build(agents, probers, maxSalts)
}

// build is Build with the salt budget as a parameter, so tests can force the fallback.
func build(agents []model.AgentInfo, probers, salts int) Plan {
	f := fleetOf(agents)
	np := planNodes(f.names, f.zones, probers, salts)
	if np.shape == shapeFallback {
		warnFallback(f.names, probers)
	}
	return f.plan(np, len(agents))
}

// fleet is the plan's view of the agents: unique node names in byte order, each node's zone and the
// IDs of its agents.
type fleet struct {
	names []string
	zones []string
	ids   [][]string
}

// fleetOf groups the agents by node. Two agents share a node during a rolling-restart overlap when
// the registry is planned as is; the node's zone is its first agent's by ID.
func fleetOf(agents []model.AgentInfo) fleet {
	type entry struct {
		name string
		a    *model.AgentInfo
	}
	sorted := make([]entry, len(agents))
	for i := range agents {
		sorted[i] = entry{planName(&agents[i]), &agents[i]}
	}
	slices.SortFunc(sorted, func(x, y entry) int {
		return cmp.Or(strings.Compare(x.name, y.name), strings.Compare(x.a.ID, y.a.ID))
	})
	var f fleet
	for _, e := range sorted {
		if n := len(f.names); n > 0 && f.names[n-1] == e.name {
			f.ids[n-1] = append(f.ids[n-1], e.a.ID)
			continue
		}
		f.names = append(f.names, e.name)
		f.zones = append(f.zones, e.a.Zone)
		f.ids = append(f.ids, []string{e.a.ID})
	}
	return f
}

// externalKey prefixes an external agent's plan name. A Kubernetes node name is a DNS subdomain and
// cannot hold the colon, so no node shares the name.
const externalKey = "external:"

// planName is the node an agent is planned as: its node, or for an external agent its own ID.
func planName(a *model.AgentInfo) string {
	if a.IsExternal() {
		return externalKey + a.ID
	}
	return a.NodeName
}

// plan maps the node plan onto agent IDs: every agent of a node probes every agent of its targets.
// Agents of one node share their peer slice, which is fine because a Plan is read-only.
func (f fleet) plan(np nodePlan, agents int) Plan {
	plan := make(Plan, agents)
	for u, targets := range np.peers {
		size := 0
		for _, v := range targets {
			size += len(f.ids[v])
		}
		peers := make([]string, 0, size)
		for _, v := range targets {
			peers = append(peers, f.ids[v]...)
		}
		// Node order is not ID order, and the sorted output is part of the determinism contract.
		sort.Strings(peers)
		for _, id := range f.ids[u] {
			plan[id] = peers
		}
	}
	return plan
}

type planShape string

const (
	shapeFullMesh planShape = "full-mesh"
	shapeSalted   planShape = "salted"
	shapeRing     planShape = "ring"
	shapeFallback planShape = "fallback"
)

// nodePlan is the plan over node indices (positions in the sorted name list), with how it was made.
type nodePlan struct {
	peers   [][]int32 // targets of each node, ascending
	shape   planShape
	salt    int // the second permutation's salt when shape is salted, else 0
	repairs [][2]int32
}

// keyed is one node's place in a permutation: its ring key, ties broken by the index, which is the
// name order.
type keyed struct {
	key uint64
	idx int32
}

func compareKeyed(a, b keyed) int {
	return cmp.Or(cmp.Compare(a.key, b.key), cmp.Compare(a.idx, b.idx))
}

/*
planNodes is the simulator's sparse_plan_30 over sorted unique names. zones is aligned with names; a
single zone (all "" included) needs no repair. salts is the search budget, maxSalts outside tests.
*/
func planNodes(names, zones []string, probers, salts int) nodePlan {
	n := len(names)
	k := max(1, probers/2)
	peers := make([][]int32, n)
	// 2k only matters for an odd probers, which validation refuses: the fallback's 2k successors must
	// not wrap around to the node itself.
	if n <= max(probers, 2*k) {
		for u := range peers {
			peers[u] = make([]int32, 0, n-1)
			for v := range n {
				if v != u {
					peers[u] = append(peers[u], int32(v))
				}
			}
		}
		return nodePlan{peers: peers, shape: shapeFullMesh}
	}

	keys0 := make([]uint64, n)
	ringKeys(keys0, 0, names)
	perm0 := permutation(make([]keyed, n), keys0)
	// Above k = 2 a search would scan all its salts for nothing.
	np := nodePlan{shape: shapeRing}
	if k <= 2 {
		np.shape = shapeFallback
		if s, ok := secondPermutation(peers, names, perm0, k, salts); ok {
			np.shape, np.salt = shapeSalted, s
		}
	}
	if np.shape != shapeSalted {
		for p, e := range perm0 {
			list := make([]int32, 0, 2*k+2)
			for d := 1; d <= 2*k; d++ {
				list = append(list, perm0[(p+d)%n].idx)
			}
			peers[e.idx] = list
		}
	}

	np.repairs = repairZonePairs(peers, zones, keys0)
	for _, list := range peers {
		slices.Sort(list)
	}
	np.peers = peers
	return np
}

// secondPermutation searches salts 1..salts for the first permutation whose k successors share no
// edge with perm0's, and on success fills peers with both halves.
func secondPermutation(peers [][]int32, names []string, perm0 []keyed, k, salts int) (int, bool) {
	n := len(names)
	// succ0[u*k : u*k+k] are u's successors in permutation 0.
	succ0 := make([]int32, n*k)
	for p, e := range perm0 {
		for d := 1; d <= k; d++ {
			succ0[int(e.idx)*k+d-1] = perm0[(p+d)%n].idx
		}
	}
	keys := make([]uint64, n)
	perm := make([]keyed, n)
	for s := 1; s <= salts; s++ {
		ringKeys(keys, s, names)
		permutation(perm, keys)
		if !disjoint(perm, succ0, k) {
			continue
		}
		for p, e := range perm {
			u := e.idx
			list := make([]int32, 0, 2*k+2)
			list = append(list, succ0[int(u)*k:int(u)*k+k]...)
			for d := 1; d <= k; d++ {
				list = append(list, perm[(p+d)%n].idx)
			}
			peers[u] = list
		}
		return s, true
	}
	return 0, false
}

// permutation fills perm with the nodes ordered by key, ties by index, and returns it.
func permutation(perm []keyed, keys []uint64) []keyed {
	for i, key := range keys {
		perm[i] = keyed{key: key, idx: int32(i)}
	}
	slices.SortFunc(perm, compareKeyed)
	return perm
}

// disjoint reports whether no edge of perm's k successors is one of permutation 0's. It stops at the
// first shared edge, which is where almost every salt ends.
func disjoint(perm []keyed, succ0 []int32, k int) bool {
	n := len(perm)
	for p, e := range perm {
		first := succ0[int(e.idx)*k : int(e.idx)*k+k]
		for d := 1; d <= k; d++ {
			if slices.Contains(first, perm[(p+d)%n].idx) {
				return false
			}
		}
	}
	return true
}

/*
repairZonePairs adds one edge for every ordered pair of present zones the permutations left without
any: zone-level alerting reasons in ordered zone pairs, so an uncovered pair is a blind spot. The
edge runs between the two zones' nodes with the lowest ringKey(0), as in the simulator.
*/
func repairZonePairs(peers [][]int32, zones []string, keys0 []uint64) [][2]int32 {
	index := map[string]int{}
	for _, z := range zones {
		index[z] = 0
	}
	if len(index) < 2 {
		return nil
	}
	names := make([]string, 0, len(index))
	for z := range index {
		names = append(names, z)
	}
	sort.Strings(names)
	for i, z := range names {
		index[z] = i
	}
	zc := len(names)
	of := make([]int, len(zones))
	lowest := make([]int32, zc)
	for i := range lowest {
		lowest[i] = -1
	}
	for u, z := range zones {
		zi := index[z]
		of[u] = zi
		if l := lowest[zi]; l < 0 || compareKeyed(keyed{keys0[u], int32(u)}, keyed{keys0[l], l}) < 0 {
			lowest[zi] = int32(u)
		}
	}
	covered := make([]bool, zc*zc)
	for u, list := range peers {
		for _, v := range list {
			covered[of[u]*zc+of[v]] = true
		}
	}
	var repairs [][2]int32
	for a := range zc {
		for b := range zc {
			if a == b || covered[a*zc+b] {
				continue
			}
			src, dst := lowest[a], lowest[b]
			peers[src] = append(peers[src], dst)
			repairs = append(repairs, [2]int32{src, dst})
		}
	}
	return repairs
}

const (
	fnvOffset = 0xcbf29ce484222325
	fnvPrime  = 0x100000001b3
)

// fnvString continues an FNV-1a 64 hash over s and the NUL that ends every part.
func fnvString(h uint64, s string) uint64 {
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= fnvPrime
	}
	return h * fnvPrime // ^= 0 is a no-op
}

// splitmix64's finalizer: FNV-1a alone barely moves for short sequential names such as n1..n12,
// which left a few dozen distinct permutations over 2000 salts.
func splitmix64(x uint64) uint64 {
	z := x + 0x9E3779B97F4A7C15
	z = (z ^ z>>30) * 0xBF58476D1CE4E5B9
	z = (z ^ z>>27) * 0x94D049BB133111EB
	return z ^ z>>31
}

// ringKey is a node's sort key in permutation salt:
// splitmix64(fnv1a64("ring" NUL decimal(salt) NUL name NUL)).
func ringKey(salt int, name string) uint64 {
	var key [1]uint64
	ringKeys(key[:], salt, []string{name})
	return key[0]
}

// ringKeys writes ringKey(salt, names[i]) to dst[i], hashing the salt's prefix once.
func ringKeys(dst []uint64, salt int, names []string) {
	var buf [20]byte
	h := fnvString(fnvOffset, "ring")
	for _, c := range strconv.AppendInt(buf[:0], int64(salt), 10) {
		h ^= uint64(c)
		h *= fnvPrime
	}
	h *= fnvPrime
	for i, name := range names {
		dst[i] = splitmix64(fnvString(h, name))
	}
}

// warnedFleet fingerprints the last fleet the fallback was logged for: Build runs on every peer
// refresh, and one WARN per fleet is what an operator can act on.
var warnedFleet atomic.Uint64

func warnFallback(names []string, probers int) {
	h := fnvString(fnvOffset, strconv.Itoa(probers))
	for _, n := range names {
		h = fnvString(h, n)
	}
	if warnedFleet.Swap(h) == h {
		return
	}
	slog.Warn("sparse plan: no second node permutation is edge-disjoint from the first, so every node "+
		"probes its probersPerNode successors in one permutation; the degree holds, the two halves are "+
		"not independent", "nodes", len(names), "probersPerNode", probers, "salts", maxSalts)
}

func resetFallbackWarning() { warnedFleet.Store(0) }

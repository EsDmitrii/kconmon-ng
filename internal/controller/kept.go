package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationv1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
)

/*
keptPeers is every in-cluster node the leader planned with, by node: the presence view's peers,
registered or lost, and every registration seen without presence. A leader without presence keeps
listing a node of it that has no registration, flagged lost. Without presence a registration that
runs out is all the leader hears of a node that hangs, and dropping the node would stop its probes
and resolve its alerts while it is still down. It leaves when its agent deregisters, a new
registration takes its place, or presence decides from the objects again. The next leader reads it
back from the Lease (keptLease).

It also holds the departures acknowledged without presence (departed), until they are in the state:
without them a node that rebooted gracefully and is still down when presence returns would be lost
once the sync grace ends.
*/
type keptPeers struct {
	mu     sync.Mutex
	byNode map[string]model.AgentInfo
	/* left is when a node's kept registration deregistered while an older one of the node stayed
	   registered (a 2.x agent beside a 3.0 one, a surge pod): the older one keeps the node only by
	   heartbeating after that, or a stale registration running out would bring back a node that left. */
	left map[string]time.Time
	// departed is by pod UID, as the state keeps departures.
	departed map[string]DepartedFact
	// silent is what the last note found without a registration: what the annotation's cap keeps longest.
	silent map[string]bool
	// version counts the changes of byNode and departed, so an unchanged set is not stored again.
	version uint64
}

// replace makes the presence view's in-cluster peers the kept set.
func (k *keptPeers) replace(peers []model.AgentInfo) {
	next := make(map[string]model.AgentInfo, len(peers))
	for i := range peers {
		if !peers[i].IsExternal() {
			next[peers[i].NodeName] = peers[i]
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.left = nil
	if !maps.EqualFunc(k.byNode, next, sameKept) {
		k.version++
	}
	k.byNode = next
}

/*
note keeps every in-cluster registration in agents, the newest per node, and returns the kept nodes
agents has no registration on, flagged lost. A node whose kept registration left (left) is noted
again only from a registration seen after that. With known, a node it does not know (deleted) is
dropped.
*/
func (k *keptPeers) note(agents []model.AgentInfo, known func(node string) bool) []model.AgentInfo {
	regs := map[string][]*model.AgentInfo{}
	for i := range agents {
		if a := &agents[i]; !a.IsExternal() {
			regs[a.NodeName] = append(regs[a.NodeName], a)
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.byNode == nil {
		k.byNode = make(map[string]model.AgentInfo, len(regs))
	}
	for node, list := range regs {
		if at, ok := k.left[node]; ok {
			list = slices.DeleteFunc(slices.Clone(list), func(a *model.AgentInfo) bool {
				return !a.LastSeen.After(at) && !a.JoinedAt.After(at)
			})
			if len(list) == 0 {
				continue
			}
			delete(k.left, node)
		}
		reg := *nodeRegistration(list, nil)
		reg.Lost = false
		if cur, ok := k.byNode[node]; !ok || !sameKept(cur, reg) {
			k.version++
		}
		k.byNode[node] = reg
	}
	/* A node that registered again since needs its departure no more: the fact would be about a pod
	   that is not the node's any longer, or one that came back. Nor does a deleted node: its pod goes
	   with it, and the state would only collect the fact again. */
	for uid, f := range k.departed {
		again := slices.ContainsFunc(regs[f.Node], func(a *model.AgentInfo) bool { return a.JoinedAt.After(f.At) })
		if again || (known != nil && f.Node != "" && !known(f.Node)) {
			delete(k.departed, uid)
			k.version++
		}
	}
	var silent []model.AgentInfo
	k.silent = map[string]bool{}
	for node := range k.byNode {
		if _, ok := regs[node]; ok {
			continue
		}
		if known != nil && !known(node) {
			delete(k.byNode, node)
			k.version++
			continue
		}
		a := k.byNode[node]
		a.Lost = true
		silent = append(silent, a)
		k.silent[node] = true
	}
	return silent
}

// forget drops the nodes whose kept registration deregistered at at.
func (k *keptPeers) forget(subjects []TopologySubject, at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, s := range subjects {
		if a, ok := k.byNode[s.NodeName]; ok && a.ID == s.AgentID && s.Labels[model.LabelExternal] != "true" {
			k.leftLocked(s.NodeName, at)
		}
	}
}

// drop drops the entry registered under agentID or by the pod podUID; it reports whether there was one.
func (k *keptPeers) drop(agentID, podUID string, at time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	dropped := false
	for node := range k.byNode {
		if a := k.byNode[node]; a.ID == agentID || (podUID != "" && a.PodUID == podUID) {
			k.leftLocked(node, at)
			dropped = true
		}
	}
	return dropped
}

func (k *keptPeers) leftLocked(node string, at time.Time) {
	delete(k.byNode, node)
	if k.left == nil {
		k.left = map[string]time.Time{}
	}
	k.left[node] = at
	k.version++
}

// depart keeps a departure acknowledged without presence; it reports whether it is new.
func (k *keptPeers) depart(uid string, fact DepartedFact) bool {
	if uid == "" {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if cur, ok := k.departed[uid]; ok && !cur.At.Before(fact.At) {
		return false
	}
	if k.departed == nil {
		k.departed = map[string]DepartedFact{}
	}
	k.departed[uid] = fact
	k.version++
	return true
}

// nodeOf is the node of the kept entry registered under agentID or by the pod podUID.
func (k *keptPeers) nodeOf(agentID, podUID string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	for node, a := range k.byNode { //nolint:gocritic // rangeValCopy: a lookup, run once per departure
		if a.ID == agentID || (podUID != "" && a.PodUID == podUID) {
			return node
		}
	}
	return ""
}

// podAddress returns the address the kept registration of the pod uid advertised, and whether one
// is kept; the Lease keeps no caller address.
func (k *keptPeers) podAddress(uid string) (string, bool) {
	if uid == "" {
		return "", false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, a := range k.byNode { //nolint:gocritic // rangeValCopy: a lookup, run once per departure
		if a.PodUID == uid {
			return a.PodIP, true
		}
	}
	return "", false
}

// pendingDepartures is a copy of the departures not in the state yet.
func (k *keptPeers) pendingDepartures() map[string]DepartedFact {
	k.mu.Lock()
	defer k.mu.Unlock()
	return maps.Clone(k.departed)
}

// settle drops the departures now in the state, unless a later one of the same pod came meanwhile.
func (k *keptPeers) settle(written map[string]DepartedFact) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for uid, f := range written {
		if cur, ok := k.departed[uid]; ok && !cur.At.After(f.At) {
			delete(k.departed, uid)
			k.version++
		}
	}
}

// seed adds what the previous leader kept, for the nodes this one has no word on yet, and the
// departures it had not stored.
func (k *keptPeers) seed(agents []model.AgentInfo, departed map[string]DepartedFact) {
	for uid, f := range departed {
		k.depart(uid, f)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.byNode == nil {
		k.byNode = make(map[string]model.AgentInfo, len(agents))
	}
	for i := range agents {
		node := agents[i].NodeName
		if _, ok := k.byNode[node]; ok {
			continue
		}
		if _, ok := k.left[node]; ok {
			continue
		}
		k.byNode[node] = agents[i]
		k.version++
	}
}

func (k *keptPeers) has(node string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.byNode[node]
	return ok
}

func (k *keptPeers) get(node string) (model.AgentInfo, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	a, ok := k.byNode[node]
	return a, ok
}

func (k *keptPeers) currentVersion() uint64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.version
}

// keptAnnotationBudget caps the annotation: the Lease is rewritten on every renewal, and the
// apiserver refuses an object whose annotations pass 256 KiB.
var keptAnnotationBudget = 128 << 10

// keptOverflow is what the budget left off the annotation; the entries stay in the leader's memory.
type keptOverflow struct{ departures, nodes int }

/*
encoded is what the Lease annotation stores ("" when there is nothing), its version, and what the
budget left out: the kept set without presence, and the departures not in the state yet either way.
Past the budget the oldest departures go first, then nodes with a registration (they matter only if
they hang right at a failover), and the silent nodes last: those are outages in progress.
*/
func (k *keptPeers) encoded(presence bool) (value string, version uint64, over keptOverflow) {
	k.mu.Lock()
	defer k.mu.Unlock()
	type entry struct {
		uid  string // a departure's; "" for a node
		node string
		at   time.Time
		size int
	}
	deps := make([]entry, 0, len(k.departed))
	var regd, silent []entry
	total := len(`{"peers":[],"departed":{}}`)
	for uid, f := range k.departed {
		b, _ := json.Marshal(f)
		e := entry{uid: uid, at: f.At, size: len(uid) + len(b) + 4}
		deps = append(deps, e)
		total += e.size
	}
	if !presence {
		for node := range k.byNode {
			b, _ := json.Marshal(keptRecordOf(k.byNode[node]))
			e := entry{node: node, size: len(b) + 1}
			if k.silent[node] {
				silent = append(silent, e)
			} else {
				regd = append(regd, e)
			}
			total += e.size
		}
	}
	slices.SortFunc(deps, func(a, b entry) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.uid, b.uid)) })
	slices.SortFunc(regd, func(a, b entry) int { return cmp.Compare(a.node, b.node) })
	slices.SortFunc(silent, func(a, b entry) int { return cmp.Compare(a.node, b.node) })
	drop := map[string]bool{}
	for _, list := range [][]entry{deps, regd, silent} {
		for _, e := range list {
			if total <= keptAnnotationBudget {
				break
			}
			total -= e.size
			if e.uid != "" {
				drop["d/"+e.uid] = true
				over.departures++
			} else {
				drop["n/"+e.node] = true
				over.nodes++
			}
		}
	}
	var doc keptDoc
	if !presence {
		for _, node := range slices.Sorted(maps.Keys(k.byNode)) {
			if !drop["n/"+node] {
				doc.Peers = append(doc.Peers, keptRecordOf(k.byNode[node]))
			}
		}
	}
	for uid, f := range k.departed {
		if !drop["d/"+uid] {
			if doc.Departed == nil {
				doc.Departed = map[string]DepartedFact{}
			}
			doc.Departed[uid] = f
		}
	}
	if len(doc.Peers) == 0 && len(doc.Departed) == 0 {
		return "", k.version, over
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return "", k.version, over
	}
	return string(b), k.version, over
}

func (k *keptPeers) reset() {
	k.mu.Lock()
	k.byNode, k.left, k.departed, k.silent = nil, nil, nil, nil
	k.version++
	k.mu.Unlock()
}

// keptDoc is the Lease annotation.
type keptDoc struct {
	Peers    []keptRecord            `json:"peers,omitempty"`
	Departed map[string]DepartedFact `json:"departed,omitempty"`
}

// sameKept compares what a kept entry is listed and stored with.
func sameKept(a, b model.AgentInfo) bool { //nolint:gocritic // hugeParam: maps.EqualFunc's signature
	return keptRecordOf(a) == keptRecordOf(b)
}

// keptRecord is one kept node as the Lease annotation stores it: what a peer list carries.
type keptRecord struct {
	Node    string `json:"node"`
	ID      string `json:"id"`
	Pod     string `json:"pod,omitempty"`
	UID     string `json:"uid,omitempty"`
	IP      string `json:"ip"`
	Zone    string `json:"zone,omitempty"`
	HTTP    int    `json:"http,omitempty"`
	UDP     int    `json:"udp,omitempty"`
	Metrics int    `json:"metrics,omitempty"`
}

func keptRecordOf(a model.AgentInfo) keptRecord { //nolint:gocritic // hugeParam: called on map values
	return keptRecord{Node: a.NodeName, ID: a.ID, Pod: a.PodName, UID: a.PodUID, IP: a.PodIP, Zone: a.Zone,
		HTTP: a.HTTPPort, UDP: a.UDPPort, Metrics: a.MetricsPort}
}

func (r *keptRecord) agent() model.AgentInfo {
	return model.AgentInfo{ID: r.ID, NodeName: r.Node, PodName: r.Pod, PodUID: r.UID, PodIP: r.IP, Zone: r.Zone,
		HTTPPort: r.HTTP, UDPPort: r.UDP, MetricsPort: r.Metrics}
}

// keptAnnotation carries the kept set on the election Lease while its holder runs without presence,
// and the departures it acknowledged then until they are in the state.
const keptAnnotation = "kconmon-ng.io/kept-peers"

const (
	// keptWriteRetry is how long the Lease writer waits after a failed write.
	keptWriteRetry = 2 * time.Second
	/* keptWritePace spaces the writes: each one can make a renewal take client-go's slow path (read,
	   then update), and writes back to back could beat it until the lease runs out. Coalescing makes
	   the wait lossless. */
	keptWritePace = time.Second
)

var errNotHolder = errors.New("not the lease holder")

/*
keptLease stores the kept set in an annotation of the election Lease, so a leader that takes over
without presence still plans the nodes its predecessor kept, the one hung at the handover included.
The Lease rather than the state ConfigMap: a missing presence grant or a broken ConfigMap is what
degrades a leader in the first place, while every leader can update its Lease (the 2.5 grant).
Written only while its holder has no presence and cleared once it has: the Lease is rewritten on
every renewal, so the set rides on it only for a degraded spell. Writes are coalesced, check the
holder (a replica that lost the lease writes nothing) and go through optimistic concurrency, so a
renewal in between makes the writer re-read rather than overwrite.
*/
type keptLease struct {
	leases   coordinationv1.LeaseInterface
	name     string
	identity string

	mu sync.Mutex
	// want is the annotation value to store ("" clears it); known says a term set it.
	want  string
	known bool
	// version is the kept set's version want was encoded from.
	version   uint64
	gen, done uint64
	written   chan struct{}
	kick      chan struct{}
}

func newKeptLease(leases coordinationv1.LeaseInterface, name, identity string) *keptLease {
	return &keptLease{leases: leases, name: name, identity: identity, written: make(chan struct{}),
		kick: make(chan struct{}, 1)}
}

// start begins a term: nothing set yet, and a writer that runs until ctx is done.
func (k *keptLease) start(ctx context.Context) {
	k.mu.Lock()
	k.want, k.known, k.version = "", false, 0
	k.done = k.gen
	k.mu.Unlock()
	go k.run(ctx)
}

// set asks for v, the kept set at version ("" with presence), to be stored.
func (k *keptLease) set(v string, version uint64) {
	k.mu.Lock()
	if k.known && k.want == v {
		k.version = version
		k.mu.Unlock()
		return
	}
	k.want, k.known, k.version = v, true, version
	k.gen++
	k.mu.Unlock()
	select {
	case k.kick <- struct{}{}:
	default:
	}
}

// current reports whether the kept set at version is what was last set.
func (k *keptLease) current(version uint64) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.known && k.want != "" && k.version == version
}

// flush waits until everything set so far is written, or ctx is done.
func (k *keptLease) flush(ctx context.Context) bool {
	k.mu.Lock()
	target := k.gen
	k.mu.Unlock()
	for {
		k.mu.Lock()
		if k.done >= target {
			k.mu.Unlock()
			return true
		}
		ch := k.written
		k.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

/*
run writes what was set last, one write at a time and keptWritePace apart. A conflict (a renewal in
between) is retried on the next pass with the latest value. A refusal the same value cannot get past
(invalid, too large, forbidden, no Lease) is given up until the value changes: retrying it would only
load the apiserver, and the renewal never carries a value the apiserver refused.
*/
func (k *keptLease) run(ctx context.Context) {
	var last time.Time
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-k.kick:
		}
		for ctx.Err() == nil {
			k.mu.Lock()
			v, g, done := k.want, k.gen, k.done
			k.mu.Unlock()
			if g == done {
				break
			}
			if wait := keptWritePace - time.Since(last); wait > 0 {
				if !sleepCtx(ctx, wait) {
					return
				}
				continue
			}
			last = time.Now()
			err := k.write(ctx, v)
			switch {
			case err == nil || errors.Is(err, errNotHolder):
				if failing {
					slog.Info("kept peers written to the lease again", "lease", k.name)
				}
				failing = false
			case keptRefused(err):
				slog.Warn("the lease refused the kept peers; not retrying until they change", "lease", k.name, "error", err)
				failing = false
			default:
				if !failing {
					slog.Warn("kept peers not written to the lease, retrying", "lease", k.name, "error", err)
				}
				failing = true
				if !sleepCtx(ctx, keptWriteRetry) {
					return
				}
				continue
			}
			k.mu.Lock()
			k.done = g
			close(k.written)
			k.written = make(chan struct{})
			k.mu.Unlock()
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// keptRefused is a refusal that writing the same value again cannot get past.
func keptRefused(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsRequestEntityTooLargeError(err) || apierrors.IsForbidden(err) ||
		apierrors.IsNotFound(err) || apierrors.IsBadRequest(err)
}

// write is one read and one optimistic update of the annotation.
func (k *keptLease) write(ctx context.Context, v string) error {
	l, err := k.leases.Get(ctx, k.name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity != k.identity {
		return errNotHolder
	}
	if l.Annotations[keptAnnotation] == v {
		return nil
	}
	if v == "" {
		delete(l.Annotations, keptAnnotation)
	} else {
		if l.Annotations == nil {
			l.Annotations = map[string]string{}
		}
		l.Annotations[keptAnnotation] = v
	}
	_, err = k.leases.Update(ctx, l, metav1.UpdateOptions{})
	return err
}

// load reads what the previous holder kept and the departures it had not stored.
func (k *keptLease) load(ctx context.Context) ([]model.AgentInfo, map[string]DepartedFact, error) {
	l, err := k.leases.Get(ctx, k.name, metav1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}
	v := l.Annotations[keptAnnotation]
	if v == "" {
		return nil, nil, nil
	}
	var doc keptDoc
	if err := json.Unmarshal([]byte(v), &doc); err != nil {
		return nil, nil, err
	}
	out := make([]model.AgentInfo, 0, len(doc.Peers))
	for i := range doc.Peers {
		if doc.Peers[i].Node != "" && doc.Peers[i].IP != "" {
			out = append(out, doc.Peers[i].agent())
		}
	}
	return out, doc.Departed, nil
}

const (
	// keptLoadTimeout bounds the read of the previous holder's kept set at the start of a term.
	keptLoadTimeout = 2 * time.Second
	// keptFlushTimeout bounds how long a Deregister waits for its departure to be stored on the Lease
	// (a write may wait out keptWritePace first); it is acknowledged either way, inside the agent's
	// 2s call.
	keptFlushTimeout = 1500 * time.Millisecond
)

// persistKept stores the kept set while this leader has no presence, and the departures not in the
// state yet; with presence and none of those it clears the annotation.
func (c *Controller) persistKept(presence bool) {
	ks := c.keptStore.Load()
	if ks == nil || !c.IsLeader() {
		return
	}
	if !presence && ks.current(c.kept.currentVersion()) {
		return
	}
	v, version, over := c.kept.encoded(presence)
	c.reportKeptOverflow(over)
	ks.set(v, version)
}

// reportKeptOverflow exports what the annotation's budget leaves out, and says so when that starts
// and when it ends.
func (c *Controller) reportKeptOverflow(over keptOverflow) {
	s := &c.series
	s.mu.Lock()
	if !c.IsLeader() {
		s.mu.Unlock()
		return
	}
	m := c.metrics.ControllerKeptOverflow
	m.WithLabelValues("departure").Set(float64(over.departures))
	m.WithLabelValues("node").Set(float64(over.nodes))
	s.mu.Unlock()
	prev := c.keptOverflow.Swap(&over)
	was := prev != nil && (prev.departures > 0 || prev.nodes > 0)
	switch is := over.departures > 0 || over.nodes > 0; {
	case is && !was:
		slog.Warn("the kept peers exceed the lease annotation's budget; a leader that takes over now misses what is left out",
			"budget", keptAnnotationBudget, "departuresLeftOut", over.departures, "nodesLeftOut", over.nodes)
	case !is && was:
		slog.Info("the kept peers fit the lease annotation again")
	}
}

// departureRecorder writes departures in one update; implemented by *StateStore.
type departureRecorder interface {
	RecordDepartures(ctx context.Context, facts map[string]DepartedFact) error
}

/*
recordPendingDepartures writes the departures acknowledged without presence into the state, once it
can be written, so presence reads those pods departed rather than lost after its sync grace. A pod
that registered again since its departure is left out: the registration voided it.
*/
func (c *Controller) recordPendingDepartures(ctx context.Context, store departureRecorder) error {
	all := c.kept.pendingDepartures()
	if len(all) == 0 || store == nil {
		return nil
	}
	pending := maps.Clone(all)
	agents := c.registry.GetAll()
	for i := range agents {
		if f, ok := pending[agents[i].PodUID]; ok && agents[i].JoinedAt.After(f.At) {
			delete(pending, agents[i].PodUID)
		}
	}
	if len(pending) > 0 {
		wctx, cancel := context.WithTimeout(ctx, stateLoadTimeout)
		defer cancel()
		if err := store.RecordDepartures(wctx, pending); err != nil {
			return err
		}
		slog.Info("recorded the departures acknowledged without presence", "count", len(pending))
	}
	c.kept.settle(all)
	c.kickPeers()
	return nil
}

/*
seedKept takes over what the previous holder kept (the nodes it planned with while it had no
presence, the ones that will not register again because they hung included) and starts the term's
writer: after the read, so this leader's first write cannot replace the set before it is read.
Registrations that arrived first win.
*/
func (c *Controller) seedKept(ctx context.Context) {
	ks := c.keptStore.Load()
	if ks == nil {
		return
	}
	lctx, cancel := context.WithTimeout(ctx, keptLoadTimeout)
	agents, departed, err := ks.load(lctx)
	cancel()
	ks.start(ctx)
	if err != nil {
		slog.Warn("the previous leader's kept peers cannot be read; nodes it kept silent are not listed", "error", err)
		return
	}
	if len(agents) == 0 && len(departed) == 0 {
		return
	}
	slog.Info("taking over the peers the previous leader kept", "nodes", len(agents), "departures", len(departed))
	c.registry.WithSnapshot(func(snapshot []model.AgentInfo) {
		if !c.IsLeader() {
			return
		}
		c.kept.seed(agents, departed)
		c.applyPeers(snapshot, false)
	})
}

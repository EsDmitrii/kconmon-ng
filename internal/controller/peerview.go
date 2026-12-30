package controller

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/controller/meshplan"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
)

// handBackDampingWindow is how long a hand-back damps the next (handBackDamped).
const handBackDampingWindow = 30 * time.Minute

// peerRefreshInterval bounds how late the peer view follows a change no event announces: a grace that
// runs out turns a silent pod lost while no object changes.
const peerRefreshInterval = 5 * time.Second

// The agent container's port names in the chart's DaemonSet; on an agent "grpc" is the UDP echo port.
const (
	agentHTTPPortName    = "http"
	agentEchoPortName    = "grpc"
	agentMetricsPortName = "metrics"
)

/*
applyPeers builds the peer view over a registry snapshot, installs it and schedules a FULL_SYNC:
after every registry change, as in 2.5, and otherwise only when the lists changed. Callers hold the
registry's notifyMu (an OnChange callback, WithSnapshot), which orders the views like the mutations
they follow.
*/
func (c *Controller) applyPeers(agents []model.AgentInfo, registryChanged bool) {
	v := c.buildPeerView(agents)
	if c.grpcServer.setPeerView(v, registryChanged) {
		c.grpcServer.schedulePeerView(v)
	}
}

// refreshPeers is applyPeers for whatever is not a registry change: pods, nodes, departures, the
// presence switches and the clock. A standby keeps no view.
func (c *Controller) refreshPeers() {
	c.publishNodeFacts()
	if !c.IsLeader() {
		return
	}
	if c.agentsUnheard() && !c.handBackDamped() {
		at := time.Now().UnixNano()
		if c.yieldLease() {
			c.handedBackAt.Store(at)
			slog.Warn("no agent heard for two agent TTLs while agent pods run: handing the lease back",
				"ttl", c.registry.TTL())
			return
		}
	}
	c.registry.WithSnapshot(func(agents []model.AgentInfo) { c.applyPeers(agents, false) })
}

/*
handBackDamped is a replica that handed the Lease back for hearing no agent and has heard none
since: it keeps the Lease. When no replica can hear the agents (a broken Service or NetworkPolicy,
every agent crashing before it registers) each would otherwise hand it on every two TTLs, and every
term opens with the leader's sync, without node_agent. The damping lasts handBackDampingWindow, so a
replica damped long ago does not keep a Lease its own node's fault stops it from serving. In memory:
a restarted replica may hand the Lease back once more.
*/
func (c *Controller) handBackDamped() bool {
	at := c.handedBackAt.Load()
	if at == 0 || c.registry.LastHeard().After(time.Unix(0, at)) || time.Since(time.Unix(0, at)) >= c.handBackDamping {
		return false
	}
	if term := c.leadingSince.Load(); c.damperLogged.Swap(term) != term {
		slog.Warn("no agent heard while agent pods run, keeping the lease: this replica handed it back once and has heard no agent since",
			"handedBackAt", time.Unix(0, at).UTC())
	}
	return true
}

/*
agentsUnheard is a leader that has heard no in-cluster agent for two agent TTLs, counted from when it
began leading at the earliest, while agent pods run: the agents are up, and the leader is the one
that cannot hear them (its node's pod network).
*/
func (c *Controller) agentsUnheard() bool {
	pw := c.podWatcher.Load()
	if pw == nil || !pw.HasSynced() {
		return false
	}
	since := max(c.registry.LastHeard().UnixNano(), c.leadingSince.Load())
	if time.Since(time.Unix(0, since)) < 2*c.registry.TTL() {
		return false
	}
	for _, pods := range pw.Snapshot() {
		for i := range pods {
			if p := &pods[i]; p.Phase == corev1.PodRunning && !p.Terminating() && !p.StartedAt.IsZero() {
				return true
			}
		}
	}
	return false
}

// kickPeers asks runPeerRefresh for a refresh now; one pending kick covers any number.
func (c *Controller) kickPeers() {
	select {
	case c.peersKick <- struct{}{}:
	default:
	}
}

// runPeerRefresh refreshes the peer view on every kick and every tick until ctx is done. Off the
// event handlers' goroutines, so no informer or store lock is held while it takes the registry's.
func (c *Controller) runPeerRefresh(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-c.peersKick:
		}
		c.refreshPeers()
	}
}

/*
buildPeerView is the plan input and what the lists carry. With presence it is registered ∪ lost by
node: one in-cluster registration per node and, per lost node whose pod has an address, the node
flagged lost (lostPeer); and every listed external agent, registered or lost for less than a day
(ExternalPresence). Without presence it is the registry as it is, which is 2.5, and on a leader
(degraded, or not yet synced) the silent nodes it keeps besides (keptPeers). The presence gauges are
published from the same computation, so they cannot disagree with the lists.
*/
func (c *Controller) buildPeerView(agents []model.AgentInfo) *peerView {
	// Recheck on refresh, including registrations that predated informer sync.
	if c.grpcServer != nil {
		for i := range agents {
			agents[i].HostIP = c.grpcServer.traceAddress(&agents[i])
		}
	}
	topology := *c.topology.Load()
	in, ok := c.presenceInput(agents)
	if !ok {
		c.registrations.reset()
		c.publishNodeState(nil, nil, nil)
		peers := c.withoutPresence(agents)
		return &peerView{plan: meshplan.Build(peers, topology), peers: peers, echoes: peers}
	}
	pres := Presence(in)
	if c.keepCordons(in, pres) {
		pres = Presence(in)
	}
	ext := c.keepExternals(in, ExternalPresence(in))
	c.publishNodeState(in.Nodes, pres, ext)
	peers, lost := c.presencePeers(in, pres, ext)
	c.kept.replace(peers)
	c.persistKept(true)
	echoes := make([]model.AgentInfo, 0, len(agents)+len(lost))
	echoes = append(append(echoes, agents...), lost...)
	return &peerView{plan: meshplan.Build(peers, topology), peers: peers, echoes: echoes}
}

// withoutPresence is the plan input of a view without presence: the registry, and on a leader the
// silent nodes it keeps besides, flagged lost.
func (c *Controller) withoutPresence(agents []model.AgentInfo) []model.AgentInfo {
	if !c.IsLeader() {
		return agents
	}
	silent := c.kept.note(agents, c.knownNodes())
	c.persistKept(false)
	if len(silent) == 0 {
		return agents
	}
	peers := append(slices.Clone(agents), silent...)
	slices.SortFunc(peers, func(a, b model.AgentInfo) int {
		return cmp.Or(cmp.Compare(a.NodeName, b.NodeName), cmp.Compare(a.ID, b.ID))
	})
	return peers
}

// knownNodes tells the nodes the node informer has, once it has synced; nil before (or without RBAC
// on nodes), when a deleted node cannot be told from a hung one.
func (c *Controller) knownNodes() func(node string) bool {
	nw := c.nodeWatcher.Load()
	if nw == nil || !nw.HasSynced() {
		return nil
	}
	names := map[string]bool{}
	for _, n := range nw.PresenceNodes() {
		names[n.Name] = true
	}
	return func(node string) bool { return names[node] }
}

/*
forgetDeparted takes in a Deregister acknowledged without presence, and returns once the Lease holds
the result or ctx is done. Degraded, the departure is kept until the state can take it
(recordPendingDepartures): presence that comes back while the node is still down must read it
departed, not lost. And the node leaves the kept set, which the registry cannot see to when the
registration ran out before the Deregister came. Waiting for the Lease keeps a node that left from
being listed lost by the next leader.
*/
func (c *Controller) forgetDeparted(ctx context.Context, agentID, podUID, node string, at time.Time) {
	c.registry.WithSnapshot(func(agents []model.AgentInfo) {
		if !c.IsLeader() {
			return
		}
		changed := false
		if podUID != "" && c.grpcServer.degraded.Load() {
			if node == "" {
				node = c.kept.nodeOf(agentID, podUID)
			}
			changed = c.kept.depart(podUID, DepartedFact{Node: node, At: at})
		}
		if c.kept.drop(agentID, podUID, time.Now()) || changed {
			c.applyPeers(agents, false)
		}
	})
	if ks := c.keptStore.Load(); ks != nil {
		fctx, cancel := context.WithTimeout(ctx, keptFlushTimeout)
		defer cancel()
		ks.flush(fctx)
	}
}

// presenceInput is presence over agents as the leader sees it now; false without the feed or the
// node watcher.
func (c *Controller) presenceInput(agents []model.AgentInfo) (*PresenceInput, bool) {
	if !c.IsLeader() {
		return nil, false
	}
	feed, ok := c.grpcServer.currentPresence()
	nw := c.nodeWatcher.Load()
	if !ok || nw == nil {
		return nil, false
	}
	state := feed.departed.Snapshot()
	return &PresenceInput{
		Nodes:          nw.PresenceNodes(),
		Pods:           feed.pods.Snapshot(),
		Agents:         agents,
		Departed:       state.Departed,
		External:       state.External,
		Cordons:        state.Cordon,
		AgentTTL:       c.registry.TTL(),
		Scheduling:     c.agentScheduling,
		LeaderSyncedAt: feed.syncedAt,
		Now:            c.grpcServer.now(),
		DepartureBound: c.departureBound,
	}, true
}

// cordonStore is the part of the state store that keeps the cordon orders.
type cordonStore interface {
	PutCordon(node string, fact CordonFact)
	DropCordon(node string)
}

/*
keepCordons stores the cordon orders DecideCordons settles and applies them to in, and reports
whether anything changed: presence then decides again with them (the bound, the maintenance gauge).
An order the store cannot take this time is decided again on the next computation.
*/
func (c *Controller) keepCordons(in *PresenceInput, pres map[string]NodePresence) bool {
	put, drop := DecideCordons(in, pres)
	if len(put) == 0 && len(drop) == 0 {
		return false
	}
	store, _ := c.grpcServer.externals().(cordonStore)
	in.Cordons = maps.Clone(in.Cordons)
	if in.Cordons == nil {
		in.Cordons = map[string]CordonFact{}
	}
	for _, node := range slices.Sorted(maps.Keys(put)) {
		f := put[node]
		in.Cordons[node] = f
		if store != nil {
			store.PutCordon(node, f)
		}
		if f.Order == cordonAssumed {
			slog.Info("a node first seen cordoned and NotReady is taken as in maintenance (order assumed)", "node", node)
		} else {
			slog.Info("cordon seen", "node", node, "order", f.Order, "ready", in.nodeReady(node))
		}
	}
	for _, node := range drop {
		delete(in.Cordons, node)
		if store != nil {
			store.DropCordon(node)
		}
	}
	return true
}

/*
keepExternals keeps the stored external registry in step with what presence decided, and returns the
verdicts without the agents it forgot.

A registered agent's fact is written (RefreshExternal) when it is missing, no longer describes the
registration, was seen externalSeenRefresh ago, or carries a removal older than the registration: a
host that came back while the leader could not write (its sync window, a degraded spell) registers
once and would otherwise keep a stale removal while it is up. When any agent needs a write, every
sighting half that old goes in the same coalesced write, so the refresh costs about two writes an
hour however many hosts there are.

An agent lost or departed for ExternalForgetAfter is deleted, its series go with it, and a lost one
is warned about once.
*/
func (c *Controller) keepExternals(in *PresenceInput, ext map[string]ExternalAgentPresence) map[string]ExternalAgentPresence {
	store := c.grpcServer.externals()
	if store == nil {
		return ext
	}
	due := func(id string, p *ExternalAgentPresence, next *ExternalFact, maxAge time.Duration) bool {
		cur, ok := in.External[id]
		switch {
		case !ok:
			return true
		case !cur.Removed.IsZero():
			return cur.Removed.Before(p.Agent.JoinedAt)
		default:
			return !externalCurrent(&cur, next, maxAge)
		}
	}
	ids := slices.Sorted(maps.Keys(ext))
	maxAge := externalSeenRefresh
	for _, id := range ids {
		if p := ext[id]; p.State == PresenceRegistered {
			next := externalFactOf(&p.Agent, in.Now)
			if due(id, &p, &next, externalSeenRefresh) {
				maxAge = externalSeenRefresh / 2
				break
			}
		}
	}
	for _, id := range ids {
		p := ext[id]
		switch {
		case p.State == PresenceRegistered:
			if next := externalFactOf(&p.Agent, in.Now); due(id, &p, &next, maxAge) {
				store.RefreshExternal(id, next, p.Agent.JoinedAt)
			}
		case p.Forget:
			store.DeleteExternal(id)
			delete(ext, id)
			if p.State == PresenceLost {
				slog.Warn("forgetting an external agent lost for a week; it is no longer reported or probed, and comes back when it registers",
					"id", id, "node", p.Agent.NodeName, "lostSince", p.Since)
			} else {
				slog.Info("forgetting an external agent removed a week ago", "id", id, "node", p.Agent.NodeName,
					"removed", p.Since)
			}
		}
	}
	return ext
}

/*
storeLastHeartbeats keeps an external agent's last heartbeat when its registration runs out: the
stored sighting can be up to externalSeenRefresh older, and its lost time is taken from it.
*/
func (c *Controller) storeLastHeartbeats(change TopologyChange) {
	if change.Reason != reasonAgentEvicted {
		return
	}
	store := c.grpcServer.externals()
	if store == nil {
		return
	}
	for _, sub := range change.Subjects {
		if sub.Labels[model.LabelExternal] != "true" || sub.LastSeen.IsZero() {
			continue
		}
		if f, ok := store.External(sub.AgentID); ok && f.Removed.IsZero() && sub.LastSeen.After(f.LastSeen) {
			f.LastSeen = sub.LastSeen
			store.RefreshExternal(sub.AgentID, f, time.Time{})
		}
	}
}

// presencePeers returns the plan input sorted by node, and the lost peers in it. It keeps the
// registration cache current on the way.
func (c *Controller) presencePeers(in *PresenceInput, pres map[string]NodePresence, ext map[string]ExternalAgentPresence,
) (peers, lost []model.AgentInfo) {
	regs := map[string][]*model.AgentInfo{}
	for i := range in.Agents {
		if a := &in.Agents[i]; !a.IsExternal() {
			regs[a.NodeName] = append(regs[a.NodeName], a)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(ext)) {
		switch p := ext[id]; {
		case !p.Listed:
		case p.State == PresenceLost:
			lost = append(lost, p.Agent)
		default:
			peers = append(peers, p.Agent)
		}
	}
	// The pick Presence makes (NodePresence.Agent), made here so that a node the informer does not
	// have gets it too.
	for node, list := range regs {
		var pod *AgentPod
		if p, ok := decisionPod(in.Pods[node]); ok {
			pod = &p
		}
		reg := nodeRegistration(list, pod)
		peers = append(peers, *reg)
		c.registrations.remember(reg, in.Pods[node])
	}
	c.registrations.forget(pres, in.Pods)

	for _, node := range slices.Sorted(maps.Keys(pres)) {
		np := pres[node]
		// A node kept silent before presence came on stays through this leader's sync grace: it is
		// not "departed", the leader just has not heard from it yet.
		held := np.State == PresenceDeparted && np.Reason == whyLeaderSync && c.kept.has(node)
		switch {
		case np.Reason == whyNodeSilent:
			if a, ok := c.silentPeer(node, &np); ok {
				lost = append(lost, a)
			}
		case (np.State == PresenceLost || held) && np.HasPod:
			if a, ok := c.lostPeer(node, &np.Pod); ok {
				lost = append(lost, a)
			}
		}
	}
	peers = append(peers, lost...)
	slices.SortFunc(peers, func(a, b model.AgentInfo) int {
		return cmp.Or(cmp.Compare(a.NodeName, b.NodeName), cmp.Compare(a.ID, b.ID))
	})
	return peers, lost
}

/*
lostPeer is what a lost node is listed with. Its last registration, when that came from the same pod:
a zone or port derived another way would relabel every pair series of the node exactly when it
turned lost. Otherwise (a leader that never saw the agent register) the pod's own: its primary
address, the agent container's named ports, and the zone the agent itself would assert or a
registration without one would get. A pod without an address is not listed: nothing would answer.
*/
func (c *Controller) lostPeer(node string, pod *AgentPod) (model.AgentInfo, bool) {
	if len(pod.PodIPs) == 0 {
		return model.AgentInfo{}, false
	}
	if reg, ok := c.registrations.get(node); ok && reg.agent.PodUID == pod.UID {
		a := reg.agent
		a.PodIP = reg.addressOn(pod)
		a.Lost = true
		return a, true
	}
	// Kept from a spell without presence, when the registration cache was off.
	if a, ok := c.kept.get(node); ok && a.PodUID != "" && a.PodUID == pod.UID {
		a.Lost = true
		return a, true
	}
	zone := pod.ConfiguredZone
	if zone == "" {
		zone = c.registry.resolveZone(node)
	}
	return model.AgentInfo{
		ID:          model.AgentID(node, pod.Name),
		NodeName:    node,
		PodName:     pod.Name,
		PodIP:       pod.PodIPs[0],
		PodUID:      pod.UID,
		Zone:        zone,
		HTTPPort:    pod.Ports[agentHTTPPortName],
		UDPPort:     pod.Ports[agentEchoPortName],
		MetricsPort: pod.Ports[agentMetricsPortName],
		Lost:        true,
	}, true
}

/*
silentPeer is what a node lost for its kubelet's silence (node_silent) is listed with: its last
registration whatever became of that pod, since someone deleting the pod of a hung node does not end
the outage its peers' probes show. Without one it is listed as any lost node, from the pod, and not
at all without a pod: the state alone carries it.
*/
func (c *Controller) silentPeer(node string, np *NodePresence) (model.AgentInfo, bool) {
	reg, ok := c.registrations.get(node)
	if !ok {
		if !np.HasPod {
			return model.AgentInfo{}, false
		}
		return c.lostPeer(node, &np.Pod)
	}
	a := reg.agent
	if np.HasPod && np.Pod.UID == a.PodUID && len(np.Pod.PodIPs) > 0 {
		a.PodIP = reg.addressOn(&np.Pod)
	}
	a.Lost = true
	return a, true
}

// registrationCache is every node's last in-cluster registration that named its pod, what a node
// that turns lost is listed with. An entry goes with its node, or with its pod once another one
// started there.
type registrationCache struct {
	mu     sync.Mutex
	byNode map[string]cachedRegistration
}

type cachedRegistration struct {
	agent model.AgentInfo
	// podAddress: the registration advertised an address its pod had, so the address follows the pod.
	podAddress bool
}

/*
addressOn is the address to probe a lost pod at: the registration's, unless that was the pod's own
address and the pod has none of it any more (a recreated sandbox): the old one is then nobody's, or
another pod's. An address the agent was told to advertise stays.
*/
func (r *cachedRegistration) addressOn(pod *AgentPod) string {
	if !r.podAddress || slices.Contains(pod.PodIPs, r.agent.PodIP) {
		return r.agent.PodIP
	}
	return pod.PodIPs[0]
}

func (rc *registrationCache) remember(reg *model.AgentInfo, pods []AgentPod) {
	if reg.PodUID == "" {
		return
	}
	podAddress := false
	for i := range pods {
		if pods[i].UID == reg.PodUID && slices.Contains(pods[i].PodIPs, reg.PodIP) {
			podAddress = true
		}
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.byNode == nil {
		rc.byNode = map[string]cachedRegistration{}
	}
	// Seen once is enough: a later look at the pod may find its new address already.
	if prev, ok := rc.byNode[reg.NodeName]; ok && sameRegistration(&prev.agent, reg) {
		podAddress = podAddress || prev.podAddress
	}
	rc.byNode[reg.NodeName] = cachedRegistration{agent: *reg, podAddress: podAddress}
}

func sameRegistration(a, b *model.AgentInfo) bool {
	return a.ID == b.ID && a.PodUID == b.PodUID && a.PodIP == b.PodIP && a.JoinedAt.Equal(b.JoinedAt)
}

/*
forget drops the entries of nodes the node informer no longer has, and of pods that are gone once
another pod on the node has started: until then nothing else can speak for the node, and a node that
hangs meanwhile is listed with the entry (silentPeer).
*/
func (rc *registrationCache) forget(nodes map[string]NodePresence, pods map[string][]AgentPod) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	maps.DeleteFunc(rc.byNode, func(node string, e cachedRegistration) bool {
		if _, known := nodes[node]; !known {
			return true
		}
		gone, succeeded := true, false
		for i := range pods[node] {
			if p := &pods[node][i]; p.UID == e.agent.PodUID {
				gone = false
			} else if !neverStarted(p) {
				succeeded = true
			}
		}
		return gone && succeeded
	})
}

func (rc *registrationCache) get(node string) (cachedRegistration, bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	e, ok := rc.byNode[node]
	return e, ok
}

func (rc *registrationCache) reset() {
	rc.mu.Lock()
	rc.byNode = nil
	rc.mu.Unlock()
}

// samePeerView reports whether two views give every agent the same lists: the same plan, and the
// same peers and echo endpoints as the wire carries them, in any order.
func samePeerView(a, b *peerView) bool {
	if a == nil || b == nil || a.fromRegistry || b.fromRegistry {
		return false
	}
	if (a.plan == nil) != (b.plan == nil) || !maps.EqualFunc(a.plan, b.plan, slices.Equal) {
		return false
	}
	return sameWire(a.peers, b.peers, peerWire) && sameWire(a.echoes, b.echoes, echoWire)
}

func peerWire(a *model.AgentInfo) proto.Message { return peerToProto(*a) }

func echoWire(a *model.AgentInfo) proto.Message {
	return &pb.EchoEndpoint{Address: a.PodIP, Port: portToProto(a.UDPPort)}
}

func sameWire(a, b []model.AgentInfo, wire func(*model.AgentInfo) proto.Message) bool {
	if len(a) != len(b) {
		return false
	}
	wa, okA := wireForms(a, wire)
	wb, okB := wireForms(b, wire)
	return okA && okB && slices.Equal(wa, wb)
}

// wireForms is each agent's message as deterministic wire bytes, sorted.
func wireForms(agents []model.AgentInfo, wire func(*model.AgentInfo) proto.Message) ([]string, bool) {
	out := make([]string, len(agents))
	for i := range agents {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(wire(&agents[i]))
		if err != nil {
			return nil, false
		}
		out[i] = string(b)
	}
	slices.Sort(out)
	return out, true
}

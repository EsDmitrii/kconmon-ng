package controller

import (
	"errors"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// ZoneResolver resolves a node's failure-domain zone. Implemented by
// *NodeWatcher; kept as an interface so the registry can be tested without one.
type ZoneResolver interface {
	ZoneFor(nodeName string) string
}

// The closed set of topology-change reasons.
const (
	reasonAgentRegistered   = "agent_registered"
	reasonZoneUpdated       = "zone_updated"
	reasonAgentDeregistered = "agent_deregistered"
	reasonAgentEvicted      = "agent_evicted"
)

// TopologySubject names ONE agent a topology change was about, with the node, zone and labels it
// had at that moment. Labels ride along so the Console's history fold can tell an external host
// from a node at every event, departures included, the same way the live topology does. LastSeen is
// an evicted agent's last heartbeat, zero otherwise; it is not published.
type TopologySubject struct {
	AgentID  string
	NodeName string
	Zone     string
	Labels   map[string]string
	LastSeen time.Time
}

// TopologyChange is what a registry mutation tells its OnChange subscribers: the reason and the
// agents it was about.
type TopologyChange struct {
	Reason   string
	Subjects []TopologySubject
}

// Events renders the change as the events to publish: ONE per subject.
func (c TopologyChange) Events() []*pb.TopologyChanged {
	if c.Reason == reasonUplinkGatewayUpdated {
		return nil
	}
	if len(c.Subjects) == 0 {
		return []*pb.TopologyChanged{{Reason: c.Reason}}
	}
	out := make([]*pb.TopologyChanged, 0, len(c.Subjects))
	for _, s := range c.Subjects {
		out = append(out, &pb.TopologyChanged{
			Reason:   c.Reason,
			NodeName: s.NodeName,
			AgentId:  s.AgentID,
			Zone:     s.Zone,
			Labels:   s.Labels,
		})
	}
	return out
}

// ErrSuperseded refuses an agent whose pod is older than the pod of the agent registered on its node:
// with two live agents on one node (DaemonSet maxSurge) each registration would otherwise evict the
// other's on every heartbeat.
var ErrSuperseded = errors.New("superseded by a newer agent pod on this node")

// AgentPodLookup finds an agent pod by UID. Implemented by *PodWatcher; an interface so the registry
// can be tested without one.
type AgentPodLookup interface {
	PodByUID(uid string) (AgentPod, bool)
}

type Registry struct {
	mu     sync.RWMutex
	agents map[string]*registeredAgent
	ttl    time.Duration
	// pods places registrations by pod UID; nil (degraded, standby) keeps the 2.5 registry by id.
	pods AgentPodLookup
	/* notifyMu orders the publications to match the mutations. Every peer update is a FULL_SYNC
	   applied by wholesale replacement, so two concurrent registrations publishing out of order
	   would leave the fleet on the older snapshot until the next change.
	   ALWAYS taken BEFORE r.mu and held until the callbacks return. The other order deadlocks:
	   notifyChange itself reads the callback list under r.mu.RLock, so a goroutine holding r.mu and
	   waiting for notifyMu would be waiting on a goroutine holding notifyMu and waiting for r.mu. */
	notifyMu     sync.Mutex
	onChange     []func(agents []model.AgentInfo, change TopologyChange)
	zoneResolver ZoneResolver
	// lastHeard is when an in-cluster agent last registered or beat, unix nanoseconds.
	lastHeard atomic.Int64
}

// LastHeard is when an in-cluster agent last registered or sent a heartbeat; zero before any.
func (r *Registry) LastHeard() time.Time {
	if n := r.lastHeard.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

type registeredAgent struct {
	info     model.AgentInfo
	lastSeen time.Time
	// zoneExplicit is set when the agent registered with its own zone; UpdateZone leaves it alone.
	zoneExplicit bool
}

func NewRegistry(ttl time.Duration) *Registry {
	return &Registry{
		agents: make(map[string]*registeredAgent),
		ttl:    ttl,
	}
}

// SetZoneResolver injects the zone resolver used to enrich agents that
// register without an explicit zone. Safe to call before serving traffic.
func (r *Registry) SetZoneResolver(zr ZoneResolver) {
	r.mu.Lock()
	r.zoneResolver = zr
	r.mu.Unlock()
}

// resolveZone is the zone a registration on nodeName gets when the agent sends none.
func (r *Registry) resolveZone(nodeName string) string {
	r.mu.RLock()
	zr := r.zoneResolver
	r.mu.RUnlock()
	return zoneOf(zr, nodeName)
}

func zoneOf(zr ZoneResolver, nodeName string) string {
	if zr == nil {
		return ""
	}
	return zr.ZoneFor(nodeName)
}

// SetPodLookup sets, or with nil removes, the pod lookup RegisterAgent places registrations with.
func (r *Registry) SetPodLookup(l AgentPodLookup) {
	r.mu.Lock()
	r.pods = l
	r.mu.Unlock()
}

// Register stores the agent under its id and returns its resolved metadata: the 2.5 registry, where
// registrations on one node live side by side. JoinedAt is the caller's when set (an arrival), else
// now. When the agent provides no zone, the zone is enriched
// from the node's failure-domain label via the configured ZoneResolver (an explicit zone is never
// overridden).
func (r *Registry) Register(info model.AgentInfo) model.AgentInfo { //nolint:gocritic // hugeParam: public API uses value semantics intentionally
	resolved, _ := r.register(info, false)
	return resolved
}

/*
RegisterAgent is Register for an agent's own registration: one in-cluster registration per node.
When the pod lookup knows the agent's pod UID, the registration replaces every other in-cluster one
on its node, or is refused with ErrSuperseded when one of them belongs to a newer pod (creation
time). Anything the lookup cannot place (no lookup, no pod UID, an unknown UID, an external agent)
is the 2.5 Register.
*/
func (r *Registry) RegisterAgent(info model.AgentInfo) (model.AgentInfo, error) { //nolint:gocritic // hugeParam: as Register
	return r.register(info, true)
}

func (r *Registry) register(info model.AgentInfo, onePerNode bool) (model.AgentInfo, error) { //nolint:gocritic // hugeParam: as Register
	/* notifyMu BEFORE r.mu, always in that order, and held across the publication: it is what makes
	   the ORDER of the FULL_SYNC broadcasts match the order of the mutations. */
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.mu.Lock()
	var replaced []TopologySubject
	var afterReplace []model.AgentInfo
	if onePerNode {
		stale, err := r.replacedLocked(&info)
		if err != nil {
			r.mu.Unlock()
			return model.AgentInfo{}, err
		}
		for _, id := range stale {
			a := r.agents[id]
			replaced = append(replaced, TopologySubject{
				AgentID: id, NodeName: a.info.NodeName, Zone: a.info.Zone, Labels: a.info.Labels,
			})
			delete(r.agents, id)
		}
		if len(replaced) > 0 {
			afterReplace = r.snapshotLocked()
		}
	}
	now := time.Now()
	if info.JoinedAt.IsZero() {
		info.JoinedAt = now
	}
	info.LastSeen = now
	if !info.IsExternal() {
		r.lastHeard.Store(now.UnixNano())
	}
	zoneExplicit := info.Zone != ""
	if !zoneExplicit {
		info.Zone = zoneOf(r.zoneResolver, info.NodeName)
	}
	if prev, ok := r.agents[info.ID]; ok && prev.info.PodIP != info.PodIP {
		// The id is node name plus pod name (the hostname off-cluster): two hosts sharing it evict
		// each other on every registration, and nothing else in the mesh shows why.
		slog.Warn("an agent registered under an id another address holds; two agents may share a node name and hostname",
			"id", info.ID, "previousAddress", prev.info.PodIP, "address", info.PodIP)
	}
	r.agents[info.ID] = &registeredAgent{
		info:         info,
		lastSeen:     now,
		zoneExplicit: zoneExplicit,
	}
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	if len(replaced) > 0 {
		// An eviction for the console's fold: these agents are gone from the node as surely as if
		// they had missed their heartbeats.
		sortSubjects(replaced)
		for _, sub := range replaced {
			slog.Info("agent replaced by a newer agent pod on its node", "id", sub.AgentID, "node", sub.NodeName, "by", info.ID)
		}
		r.notifyChange(afterReplace, TopologyChange{Reason: reasonAgentEvicted, Subjects: replaced})
	}
	slog.Info("agent registered", "id", info.ID, "node", info.NodeName, "zone", info.Zone)
	// info is post-enrichment, so the event carries the zone the registry
	// actually stored rather than the (possibly empty) one the agent sent.
	r.notifyChange(snapshot, TopologyChange{
		Reason:   reasonAgentRegistered,
		Subjects: []TopologySubject{{AgentID: info.ID, NodeName: info.NodeName, Zone: info.Zone, Labels: info.Labels}},
	})
	return info, nil
}

// replacedLocked is what a placed registration of info replaces: the ids of the other in-cluster
// registrations on its node. ErrSuperseded when one of them, or the one under its own id, belongs
// to a newer pod. Caller holds r.mu.
func (r *Registry) replacedLocked(info *model.AgentInfo) ([]string, error) {
	if r.pods == nil || info.PodUID == "" || info.IsExternal() {
		return nil, nil
	}
	pod, ok := r.pods.PodByUID(info.PodUID)
	if !ok {
		return nil, nil
	}
	var stale []string
	for id, a := range r.agents {
		if a.info.IsExternal() || (a.info.NodeName != info.NodeName && id != info.ID) {
			continue
		}
		if uid := a.info.PodUID; uid != "" && uid != info.PodUID {
			if other, ok := r.pods.PodByUID(uid); ok && comparePodAge(&other, &pod) < 0 {
				return nil, ErrSuperseded
			}
		}
		if id != info.ID {
			stale = append(stale, id)
		}
	}
	return stale, nil
}

// UpdateZone sets the zone for every agent registered on nodeName without a zone of its own and, if
// any were changed, broadcasts a peer update to subscribers. Agents that resolve their zone at
// registration time will keep the new value on re-registration.
func (r *Registry) UpdateZone(nodeName, zone string) {
	/* notifyMu BEFORE r.mu, always in that order, and held across the publication: it is what makes
	   the ORDER of the FULL_SYNC broadcasts match the order of the mutations. */
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.mu.Lock()
	var subjects []TopologySubject
	for _, agent := range r.agents {
		if agent.info.NodeName == nodeName && !agent.zoneExplicit && agent.info.Zone != zone {
			agent.info.Zone = zone
			subjects = append(subjects, TopologySubject{
				AgentID: agent.info.ID, NodeName: nodeName, Zone: zone, Labels: agent.info.Labels,
			})
		}
	}
	var snapshot []model.AgentInfo
	if len(subjects) > 0 {
		snapshot = r.snapshotLocked()
	}
	r.mu.Unlock()

	if len(subjects) > 0 {
		slog.Info("agent zone updated", "node", nodeName, "zone", zone)
		// Map iteration order is random, so subjects are sorted: the order
		// decides the order of the published events, and a nondeterministic
		// event stream is untestable and needlessly hard to diff in history.
		sortSubjects(subjects)
		r.notifyChange(snapshot, TopologyChange{Reason: reasonZoneUpdated, Subjects: subjects})
	}
}

// Deregister removes the agent registered under agentID.
func (r *Registry) Deregister(agentID string) {
	r.DeregisterPod(agentID, "")
}

/*
DeregisterPod removes what a leaving pod registered: the registration under agentID unless it names
another pod, and any in-cluster registration of podUID under another id (after a failover the agent
may deregister under an id this registry never saw). An empty podUID is Deregister.
*/
func (r *Registry) DeregisterPod(agentID, podUID string) {
	// notifyMu BEFORE r.mu, always; see the field.
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.mu.Lock()
	// The placement is read BEFORE the delete: after it, nothing in this
	// process knows which node the agent was on, and an unattributed departure
	// is one the console's fold can never apply.
	var subjects []TopologySubject
	for id, a := range r.agents {
		own := id == agentID && (podUID == "" || a.info.PodUID == "" || a.info.PodUID == podUID)
		samePod := podUID != "" && a.info.PodUID == podUID && !a.info.IsExternal()
		if !own && !samePod {
			continue
		}
		subjects = append(subjects, TopologySubject{
			AgentID: id, NodeName: a.info.NodeName, Zone: a.info.Zone, Labels: a.info.Labels,
		})
		delete(r.agents, id)
	}
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	if len(subjects) > 0 {
		sortSubjects(subjects)
		for _, sub := range subjects {
			slog.Info("agent deregistered", "id", sub.AgentID)
		}
		r.notifyChange(snapshot, TopologyChange{Reason: reasonAgentDeregistered, Subjects: subjects})
	}
}

// Get returns the agent registered under agentID.
func (r *Registry) Get(agentID string) (model.AgentInfo, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.agents[agentID]
	if !ok {
		return model.AgentInfo{}, false
	}
	return a.info, true
}

// ResetQuiet drops every registered agent WITHOUT notifying subscribers; it is the demotion path.
// The streams still attached here would read a notification as "every agent deregistered" and
// probe an empty mesh, and a replica that no longer leads has nothing to announce about the fleet.
func (r *Registry) ResetQuiet() {
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.mu.Lock()
	count := len(r.agents)
	r.agents = make(map[string]*registeredAgent)
	r.mu.Unlock()

	if count > 0 {
		slog.Info("registry cleared after losing leadership", "agents", count)
	}
}

func (r *Registry) Heartbeat(agentID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	agent, ok := r.agents[agentID]
	if !ok {
		return false
	}

	now := time.Now()
	agent.lastSeen = now
	agent.info.LastSeen = now
	if !agent.info.IsExternal() {
		r.lastHeard.Store(now.UnixNano())
	}
	return true
}

func (r *Registry) GetPeers(excludeID string) []model.AgentInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	peers := make([]model.AgentInfo, 0, len(r.agents))
	for id, agent := range r.agents {
		if id != excludeID {
			peers = append(peers, agent.info)
		}
	}
	return peers
}

func (r *Registry) GetAll() []model.AgentInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()

	agents := make([]model.AgentInfo, 0, len(r.agents))
	for _, agent := range r.agents {
		agents = append(agents, agent.info)
	}
	return agents
}

func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.agents)
}

// HasPod reports whether an in-cluster agent is registered with the pod UID uid.
func (r *Registry) HasPod(uid string) bool {
	_, ok := r.podCallers(uid)
	return ok
}

// PodCallers returns the addresses the in-cluster registrations of the pod uid came from.
func (r *Registry) PodCallers(uid string) []string {
	callers, _ := r.podCallers(uid)
	return callers
}

// NodeCallers returns the addresses the in-cluster registrations naming node came from.
func (r *Registry) NodeCallers(node string) []string {
	return r.CallersOf(node, "", "")
}

// CallersOf returns the addresses the in-cluster registrations naming node (any when "") with the
// pod UID uid (any when "") came from, the registration under the id except left out.
func (r *Registry) CallersOf(node, uid, except string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	callers := make([]string, 0, len(r.agents))
	for id, a := range r.agents {
		switch {
		case id == except && except != "", a.info.IsExternal(), a.info.Caller == "",
			node != "" && a.info.NodeName != node, uid != "" && a.info.PodUID != uid:
			continue
		}
		callers = append(callers, a.info.Caller)
	}
	return callers
}

/*
DropRegistrations removes the registrations under the ids in stale whose JoinedAt is still the one
given, so that one replaced since is kept, and announces them as evicted. It returns how many it
removed.
*/
func (r *Registry) DropRegistrations(stale map[string]time.Time) int {
	// notifyMu BEFORE r.mu, always; see the field.
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.mu.Lock()
	var subjects []TopologySubject
	for id, joined := range stale {
		a, ok := r.agents[id]
		if !ok || !a.info.JoinedAt.Equal(joined) {
			continue
		}
		subjects = append(subjects, TopologySubject{
			AgentID: id, NodeName: a.info.NodeName, Zone: a.info.Zone, Labels: a.info.Labels, LastSeen: a.lastSeen,
		})
		delete(r.agents, id)
	}
	snapshot := r.snapshotLocked()
	r.mu.Unlock()
	if len(subjects) > 0 {
		sortSubjects(subjects)
		r.notifyChange(snapshot, TopologyChange{Reason: reasonAgentEvicted, Subjects: subjects})
	}
	return len(subjects)
}

func (r *Registry) podCallers(uid string) (callers []string, registered bool) {
	if uid == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, a := range r.agents {
		if a.info.PodUID != uid || a.info.IsExternal() {
			continue
		}
		registered = true
		if a.info.Caller != "" {
			callers = append(callers, a.info.Caller)
		}
	}
	return callers, registered
}

// GetByNodeName returns the registered agent running on nodeName. If several agents share a node
// (an old pod that left without deregistering, until its TTL runs out), the most recent
// registration wins: that is the replacement, the other one is dead. The bool is false when no
// agent is registered for that node.
func (r *Registry) GetByNodeName(nodeName string) (model.AgentInfo, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var best *registeredAgent
	for _, agent := range r.agents {
		if agent.info.NodeName != nodeName {
			continue
		}
		if best == nil || newerRegistration(agent, best) {
			best = agent
		}
	}
	if best == nil {
		return model.AgentInfo{}, false
	}
	return best.info, true
}

// newerRegistration orders agents on one node: latest JoinedAt, then latest heartbeat, then id, so
// the choice never depends on map iteration order.
func newerRegistration(a, b *registeredAgent) bool {
	if !a.info.JoinedAt.Equal(b.info.JoinedAt) {
		return a.info.JoinedAt.After(b.info.JoinedAt)
	}
	if !a.lastSeen.Equal(b.lastSeen) {
		return a.lastSeen.After(b.lastSeen)
	}
	return a.info.ID > b.info.ID
}

func (r *Registry) EvictStale() int {
	// notifyMu BEFORE r.mu, always; see the field.
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.mu.Lock()
	evicted := 0
	cutoff := time.Now().Add(-r.ttl)

	type evictedEntry struct {
		subject  TopologySubject
		lastSeen time.Time
	}
	var evictedList []evictedEntry

	for id, agent := range r.agents {
		if agent.lastSeen.Before(cutoff) {
			evictedList = append(evictedList, evictedEntry{
				subject: TopologySubject{
					AgentID: id, NodeName: agent.info.NodeName, Zone: agent.info.Zone, Labels: agent.info.Labels,
					LastSeen: agent.lastSeen,
				},
				lastSeen: agent.lastSeen,
			})
			delete(r.agents, id)
			evicted++
		}
	}
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	for _, e := range evictedList {
		slog.Warn("agent evicted (TTL expired)",
			"id", e.subject.AgentID, "node", e.subject.NodeName, "lastSeen", e.lastSeen)
	}
	if evicted > 0 {
		// One sweep can take several agents on DIFFERENT nodes; each is its own
		// subject, or the fold would only ever see one of them leave.
		subjects := make([]TopologySubject, 0, len(evictedList))
		for _, e := range evictedList {
			subjects = append(subjects, e.subject)
		}
		sortSubjects(subjects)
		r.notifyChange(snapshot, TopologyChange{Reason: reasonAgentEvicted, Subjects: subjects})
	}
	return evicted
}

// SetTTL changes the eviction TTL (a config reload); the next EvictStale sweep uses it.
func (r *Registry) SetTTL(ttl time.Duration) {
	r.mu.Lock()
	r.ttl = ttl
	r.mu.Unlock()
}

// TTL is the eviction TTL in force.
func (r *Registry) TTL() time.Duration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ttl
}

// WithSnapshot runs fn on the current agent list in order with every published change: it holds
// notifyMu like the mutators, so nothing fn derives from the list can overtake, or be overtaken by, a
// change's OnChange callbacks.
func (r *Registry) WithSnapshot(fn func(agents []model.AgentInfo)) {
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.mu.RLock()
	snapshot := r.snapshotLocked()
	r.mu.RUnlock()
	fn(snapshot)
}

func (r *Registry) OnChange(fn func(agents []model.AgentInfo, change TopologyChange)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onChange = append(r.onChange, fn)
}

// sortSubjects orders subjects by agent id so a multi-subject change publishes
// its events in a deterministic order regardless of Go's map iteration.
func sortSubjects(subjects []TopologySubject) {
	sort.Slice(subjects, func(i, j int) bool { return subjects[i].AgentID < subjects[j].AgentID })
}

func (r *Registry) snapshotLocked() []model.AgentInfo {
	agents := make([]model.AgentInfo, 0, len(r.agents))
	for _, a := range r.agents {
		agents = append(agents, a.info)
	}
	return agents
}

func (r *Registry) notifyChange(agents []model.AgentInfo, change TopologyChange) {
	r.mu.RLock()
	callbacks := make([]func([]model.AgentInfo, TopologyChange), len(r.onChange))
	copy(callbacks, r.onChange)
	r.mu.RUnlock()

	for _, fn := range callbacks {
		fn(agents, change)
	}
}

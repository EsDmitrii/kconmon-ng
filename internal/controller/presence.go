package controller

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	corev1 "k8s.io/api/core/v1"
)

// PresenceGrace is how long an agent pod may stay unregistered before its silence means lost. It runs
// from the latest of the leader's sync, the pod's creation and the agent container's start, so a
// leader that just took over, a pod that was just created and an agent that just (re)started get to
// register first.
const PresenceGrace = model.PresenceGrace

// PresenceState is a node's agent state, the state label of node_agent.
type PresenceState string

const (
	PresenceRegistered  PresenceState = "registered"
	PresenceLost        PresenceState = "lost"
	PresenceDeparted    PresenceState = "departed"
	PresenceAbsent      PresenceState = "absent"
	PresenceNotExpected PresenceState = "not_expected"
)

// PresenceStates is every PresenceState, for one-hot gauges.
var PresenceStates = []PresenceState{
	PresenceRegistered, PresenceLost, PresenceDeparted, PresenceAbsent, PresenceNotExpected,
}

// AgentPodState is the state of a node's agent pod, the state label of node_agent_pod.
type AgentPodState string

const (
	AgentPodReady     AgentPodState = "ready"
	AgentPodNotReady  AgentPodState = "not_ready"
	AgentPodCrashLoop AgentPodState = "crashloop"
	AgentPodPending   AgentPodState = "pending"
	AgentPodNone      AgentPodState = "none"
)

// AgentPodStates is every AgentPodState, for one-hot gauges.
var AgentPodStates = []AgentPodState{
	AgentPodReady, AgentPodNotReady, AgentPodCrashLoop, AgentPodPending, AgentPodNone,
}

// PresenceReason names the rule that decided a state, for logs and tests.
type PresenceReason string

const (
	whyRegistered   PresenceReason = "registered"
	whyNoPod        PresenceReason = "no_pod"
	whyNotEligible  PresenceReason = "not_eligible"
	whyDeregistered PresenceReason = "deregistered"
	whyTerminating  PresenceReason = "terminating"
	whyGrace        PresenceReason = "grace"
	whyLeaderSync   PresenceReason = "leader_sync"
	whyRestart      PresenceReason = "restart"
	whyNeverStarted PresenceReason = "never_started"
	whySilent       PresenceReason = "silent"
	whyNodeSilent   PresenceReason = "node_silent"
	// whyDepartureExpired: a departure fact older than the bound, on a node not in ordered maintenance.
	whyDepartureExpired PresenceReason = "departure_expired"
)

// PresenceNode is what presence needs from one Node object.
type PresenceNode struct {
	Name        string
	Zone        string
	Ready       bool
	Schedulable bool
	// Silent: the Ready condition is Unknown after the kubelet had reported, so nothing on the node
	// reaches the API server. A kubelet that reports NotReady itself (joining, CNI not up) is not silent.
	Silent bool
	// Cordon is what the node object said when the cordon was first seen; zero while schedulable.
	Cordon CordonSight
	Labels map[string]string
	Taints []corev1.Taint
}

// CordonSight is the node object in which a watcher first saw a cordon.
type CordonSight struct {
	// Ready is the Ready condition in that same object.
	Ready bool
	// FirstSight: the watcher never saw the node schedulable; it was cordoned before the watcher
	// listed it.
	FirstSight bool
}

// PresenceInput is one consistent view of everything presence reads. Nothing in it is modified.
type PresenceInput struct {
	Nodes []PresenceNode
	// Pods are the agent pods by node (PodWatcher.Snapshot).
	Pods map[string][]AgentPod
	// Agents is the registry (Registry.GetAll). External agents are no node's agents: Presence skips
	// them, ExternalPresence reads only them.
	Agents []model.AgentInfo
	// Departed are the departure facts by pod UID (StateStore.Snapshot().Departed).
	Departed map[string]DepartedFact
	// Scheduling is the agent DaemonSet's constraints; nil keeps the 2.5.2 rule (schedulable nodes).
	Scheduling *AgentScheduling
	// External is the external agents' registry as stored (StateStore.Snapshot().External).
	External map[string]ExternalFact
	// AgentTTL is the registry's: an agent last seen at t has no registration left after t + AgentTTL.
	AgentTTL time.Duration
	// LeaderSyncedAt is when this leader's informers synced and its state was read.
	LeaderSyncedAt time.Time
	Now            time.Time
	// Grace is the lost grace; zero means PresenceGrace.
	Grace time.Duration
	// DepartureBound is how long a departure fact keeps a node departed, counted from the fact; zero
	// means config.DefaultDepartureBound.
	DepartureBound time.Duration
	// Cordons are the stored cordon orders by node (StateStore.Snapshot().Cordon).
	Cordons map[string]CordonFact
}

// NodePresence is one node's verdict, with what it was derived from.
type NodePresence struct {
	State    PresenceState
	PodState AgentPodState
	Reason   PresenceReason
	// Zone, Ready and Schedulable are the Node's.
	Zone        string
	Ready       bool
	Schedulable bool
	// Pod is the agent pod the state was decided on (decisionPod) when HasPod.
	Pod    AgentPod
	HasPod bool
	// Agent is the node's registration when State is registered, zero otherwise.
	Agent model.AgentInfo
	// GraceEnds is when an unregistered pod's grace ends (in the past once lost); zero when no grace
	// applies. The state only changes by time at this instant.
	GraceEnds time.Time
	// DepartedSince is what a departed state rests on: the departure fact's time, or the pod's
	// deletionTimestamp when it is terminating. Zero unless departed and exported.
	DepartedSince time.Time
	// Maintenance is node_maintenance: cordoned for maintenance (ordered) and down, NotReady or with
	// its agent departed. A cordon on a live node, or one placed after the trouble, is no maintenance.
	Maintenance bool
}

// Withheld is a state the gauges leave out: a grace in which the leader cannot know yet whether the
// agent will speak (its own sync, a pod's first run). The rules keep the last word meanwhile.
func (np *NodePresence) Withheld() bool {
	return np.Reason == whyLeaderSync || np.Reason == whyGrace
}

/*
Presence decides every node's agent state on the node's decision pod (decisionPod). It is a pure
function of in: the nodes keyed by name,
never by address, so a pod IP reused on another node or a node re-added under the same name carries
nothing over. A node is in the result exactly when the node informer has it.

The rules, first match wins:
  - registered: an in-cluster registration names the node.
  - absent / not_expected: no agent pod; absent when the node expects one.
  - departed: the pod's UID has a departure fact taken at least a second after the agent container's
    latest start (a newer start voids it: the agent came back, so a later silence is not that
    departure), younger than the departure bound. Past the bound the node ends up lost
    (departure_expired): a node that went and never came back.
  - departed: the pod is terminating on a Ready node, until its deletionTimestamp plus the grace; it
    leaves by plan, with or without a fact (2.x agents send no pod UID).
  - lost (node_silent): the node's kubelet went silent and no started pod can speak for it (none, or
    one that never started): nothing can start there, so there is no grace.
  - inside the grace the agent may still register, and the grace decides:
  - withheld (leader_sync): the grace is this leader's own sync (it started after the pod's creation
    and the container's start); the leader knows nothing of the agent yet.
  - departed or lost (restart): the container restarted in place, and the node keeps the state it had
    before the start: departed when a departure fact covered the previous run, else lost. A lost
    agent that restarts stays lost; a node back from a panic never reads departed.
  - withheld (grace): the pod's first run (its creation or first start), not known yet either way.
    Withheld states carry departed here, and the gauges leave them out (NodePresence.Withheld).
  - absent: the container never started; nothing was there to lose (PodState pending).
  - lost: the pod is there, the agent is silent.
*/
func Presence(in *PresenceInput) map[string]NodePresence {
	grace := in.Grace
	if grace <= 0 {
		grace = PresenceGrace
	}
	agents := make(map[string][]*model.AgentInfo, len(in.Agents))
	for i := range in.Agents {
		if a := &in.Agents[i]; !a.IsExternal() {
			agents[a.NodeName] = append(agents[a.NodeName], a)
		}
	}
	out := make(map[string]NodePresence, len(in.Nodes))
	for i := range in.Nodes {
		n := &in.Nodes[i]
		np := NodePresence{Zone: n.Zone, Ready: n.Ready, Schedulable: n.Schedulable}
		np.Pod, np.HasPod = decisionPod(in.Pods[n.Name])
		var pod *AgentPod
		if np.HasPod {
			pod = &np.Pod
		}
		np.PodState = agentPodState(pod)
		np.State, np.Reason, np.GraceEnds = decide(n, pod, agents[n.Name], in, grace)
		np.DepartedSince = departedSince(&np, in)
		np.Maintenance = in.ordered(n) && (!n.Ready || (np.State == PresenceDeparted && !np.Withheld()))
		if np.State == PresenceRegistered {
			np.Agent = *nodeRegistration(agents[n.Name], pod)
		}
		out[n.Name] = np
	}
	return out
}

func decide(n *PresenceNode, pod *AgentPod, regs []*model.AgentInfo, in *PresenceInput, grace time.Duration,
) (PresenceState, PresenceReason, time.Time) {
	switch {
	case len(regs) > 0:
		return PresenceRegistered, whyRegistered, time.Time{}
	case pod == nil:
		switch {
		case !agentExpected(n, in.Scheduling):
			return PresenceNotExpected, whyNotEligible, time.Time{}
		case n.Silent:
			return PresenceLost, whyNodeSilent, time.Time{}
		default:
			return PresenceAbsent, whyNoPod, time.Time{}
		}
	}
	fact, hasFact := in.Departed[pod.UID]
	held := hasFact && factHolds(fact, pod)
	if held && in.factCurrent(n, fact) {
		return PresenceDeparted, whyDeregistered, time.Time{}
	}
	// Only a Ready node's kubelet carries a deletion out; on a NotReady one, or once the deletion is
	// overdue, a silent agent is the node's silence, not a planned exit.
	if pod.Terminating() && n.Ready {
		if deadline := pod.DeletionTimestamp.Add(grace); in.Now.Before(deadline) {
			return PresenceDeparted, whyTerminating, deadline
		}
	}
	if n.Silent && neverStarted(pod) {
		return PresenceLost, whyNodeSilent, time.Time{}
	}
	pod0 := latest(pod.CreationTimestamp, latestStart(pod))
	ends := latest(in.LeaderSyncedAt, pod0).Add(grace)
	if in.Now.Before(ends) {
		switch {
		case !in.LeaderSyncedAt.Before(pod0):
			return PresenceDeparted, whyLeaderSync, ends
		case !restarted(pod):
			return PresenceDeparted, whyGrace, ends
		case hasFact && factCoveredPreviousRun(fact, pod) && in.factCurrent(n, fact):
			return PresenceDeparted, whyRestart, ends
		default:
			return PresenceLost, whyRestart, ends
		}
	}
	if neverStarted(pod) {
		return PresenceAbsent, whyNeverStarted, ends
	}
	if held {
		return PresenceLost, whyDepartureExpired, ends
	}
	return PresenceLost, whySilent, ends
}

/*
factCurrent is whether a departure fact on n is younger than the bound, or n is in ordered
maintenance, which has none. The bound counts from the fact, which the state keeps across failovers,
so a new leader reads the same age.
*/
func (in *PresenceInput) factCurrent(n *PresenceNode, fact DepartedFact) bool {
	if in.ordered(n) {
		return true
	}
	bound := in.DepartureBound
	if bound <= 0 {
		bound = config.DefaultDepartureBound
	}
	return in.Now.Before(fact.At.Add(bound))
}

func (in *PresenceInput) nodeReady(name string) bool {
	for i := range in.Nodes {
		if in.Nodes[i].Name == name {
			return in.Nodes[i].Ready
		}
	}
	return false
}

// ordered is a cordoned node whose stored cordon came before its trouble, or is assumed to have.
func (in *PresenceInput) ordered(n *PresenceNode) bool {
	f, ok := in.Cordons[n.Name]
	return !n.Schedulable && ok && f.ordered()
}

/*
DecideCordons is what the leader stores of the cordons after a presence computation: the order of
each cordon not stored yet, and the nodes whose cordon is gone (lifted, or the node deleted). A
cordon counts as placed before the trouble when the object that first showed it says Ready and the
agent is not lost; a node the watcher first saw already cordoned and NotReady is assumed in
maintenance (owner call 2b); anything else came after the trouble.
*/
func DecideCordons(in *PresenceInput, pres map[string]NodePresence) (put map[string]CordonFact, drop []string) {
	known := make(map[string]bool, len(in.Nodes))
	for i := range in.Nodes {
		n := &in.Nodes[i]
		known[n.Name] = true
		_, stored := in.Cordons[n.Name]
		switch {
		case n.Schedulable && stored:
			drop = append(drop, n.Name)
		case !n.Schedulable && !stored:
			order := cordonAfter
			switch {
			case n.Cordon.Ready && pres[n.Name].State != PresenceLost:
				order = cordonBefore
			case !n.Cordon.Ready && n.Cordon.FirstSight:
				order = cordonAssumed
			}
			if put == nil {
				put = map[string]CordonFact{}
			}
			put[n.Name] = CordonFact{Seen: in.Now, Order: order}
		}
	}
	for _, node := range slices.Sorted(maps.Keys(in.Cordons)) {
		if !known[node] {
			drop = append(drop, node)
		}
	}
	return put, drop
}

// departedSince is the time np's departed state rests on (NodePresence.DepartedSince).
func departedSince(np *NodePresence, in *PresenceInput) time.Time {
	if np.State != PresenceDeparted || np.Withheld() || !np.HasPod {
		return time.Time{}
	}
	if np.Reason == whyTerminating {
		return np.Pod.DeletionTimestamp
	}
	return in.Departed[np.Pod.UID].At
}

/*
restarted is a pod whose latest run is not its first: the kubelet restarted the container in place.
A first run that ended (terminated, no restart yet) is still the first.
*/
func restarted(p *AgentPod) bool {
	return p.RestartCount > 0 || (!p.StartedAt.IsZero() && !p.LastStartedAt.IsZero())
}

/*
factCoveredPreviousRun is whether a departure fact that no longer holds (the container started again
after it) was taken in the run before the latest one, a full second after that run's start. While the
container waits between runs that start is unknown, and a fact still stored was taken before the
latest run: a registration of the pod would have cleared it.
*/
func factCoveredPreviousRun(fact DepartedFact, pod *AgentPod) bool {
	prev := previousStart(pod)
	return prev.IsZero() || !fact.At.Before(prev.Add(time.Second))
}

// nodeRegistration picks the registration that speaks for the node: the current pod's, else the
// newest one (a 2.x agent beside a 3.0 one during a mixed rollout).
func nodeRegistration(regs []*model.AgentInfo, pod *AgentPod) *model.AgentInfo {
	if pod != nil {
		for _, a := range regs {
			if a.PodUID == pod.UID {
				return a
			}
		}
	}
	return slices.MaxFunc(regs, func(a, b *model.AgentInfo) int {
		if c := a.JoinedAt.Compare(b.JoinedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

/*
decisionPod is the pod presence decides on: CurrentPod, unless that one never started and an older
live pod did. A surge pod stuck Pending beside a running one would otherwise turn a hang of that
node into absent.
*/
func decisionPod(pods []AgentPod) (AgentPod, bool) {
	cur, ok := CurrentPod(pods)
	if !ok || cur.Terminating() || !neverStarted(&cur) {
		return cur, ok
	}
	var started []AgentPod
	for i := range pods {
		if !pods[i].Terminating() && !neverStarted(&pods[i]) {
			started = append(started, pods[i])
		}
	}
	if p, ok := CurrentPod(started); ok {
		return p, true
	}
	return cur, true
}

// factHolds is whether a departure fact still covers pod: taken a full second after the agent
// container's latest start, since startedAt has one-second resolution and a container restarted in
// the second of the Deregister (a liveness kill) would otherwise read as started before it.
func factHolds(fact DepartedFact, pod *AgentPod) bool {
	return !fact.At.Before(latestStart(pod).Add(time.Second))
}

/*
latestStart is when the agent container last started, on the controller's clock (StartSeen) when the
pod watcher stamped it: a node clock off by hours would hold a grace, or a departure, for as long.
StartedAt is only set while it runs; between the runs of a crash loop only the last terminated state
has it, and a run that began after a planned departure voids that departure as much as a running one
does.
*/
func latestStart(p *AgentPod) time.Time {
	if !p.StartSeen.IsZero() {
		return p.StartSeen
	}
	return latest(p.StartedAt, p.LastStartedAt)
}

// previousStart is when the run before the latest one started, while the latest one runs; zero when
// unknown.
func previousStart(p *AgentPod) time.Time {
	if p.StartedAt.IsZero() {
		return time.Time{}
	}
	if !p.PrevStartSeen.IsZero() {
		return p.PrevStartSeen
	}
	return p.LastStartedAt
}

// neverStarted is a pod whose agent container has not run once, so it can never have registered.
func neverStarted(p *AgentPod) bool {
	return p.StartedAt.IsZero() && p.LastStartedAt.IsZero() && p.RestartCount == 0
}

func latest(ts ...time.Time) time.Time {
	var m time.Time
	for _, t := range ts {
		if t.After(m) {
			m = t
		}
	}
	return m
}

// crashLoopBackOff is the kubelet's waiting reason between the restarts of a crashing container.
const crashLoopBackOff = "CrashLoopBackOff"

// agentPodState classifies the node's current agent pod; nil is none.
func agentPodState(p *AgentPod) AgentPodState {
	switch {
	case p == nil:
		return AgentPodNone
	case p.WaitingReason == crashLoopBackOff:
		return AgentPodCrashLoop
	case p.Phase == corev1.PodPending || neverStarted(p):
		return AgentPodPending
	case p.Ready:
		return AgentPodReady
	default:
		return AgentPodNotReady
	}
}

const (
	// ExternalLostListed is how long a lost external agent stays in the plan and the peer lists: its
	// probes are the evidence of an outage, but a host gone for good would cost its probers forever.
	ExternalLostListed = 24 * time.Hour
	// ExternalForgetAfter is how long a lost or departed external agent is remembered. 3.0 has no other
	// way to remove one, and a decommissioned host would otherwise read lost for good.
	ExternalForgetAfter = 7 * 24 * time.Hour
)

// ExternalAgentPresence is one external agent's verdict.
type ExternalAgentPresence struct {
	State  PresenceState // registered, lost or departed
	Reason PresenceReason
	// Agent is the registration when registered, otherwise the agent as stored, Lost set when lost.
	Agent model.AgentInfo
	// Since is when a lost agent turned lost, or when a departed one was removed. The lost time is
	// derived from the stored sighting, not from this leader's sync, so a failover does not reset it.
	Since time.Time
	// Listed: the agent is planned and in the peer lists (registered, or lost for less than
	// ExternalLostListed and with an address).
	Listed bool
	// Forget: lost or departed for ExternalForgetAfter; its fact is to be dropped.
	Forget bool
	// GraceEnds is when an unregistered agent's grace ends; zero when no grace applies.
	GraceEnds time.Time
}

/*
ExternalPresence decides every external agent's state, keyed by agent ID: those registered now and
those the state stores. It is a pure function of in, like Presence, and reads only the external
agents. The rules, first match wins:
  - registered: the registry has the agent.
  - departed: the stored fact was removed (an acknowledged Deregister).
  - departed: inside the grace, which runs from the leader's sync or from when the agent's
    registration ran out (its last sighting plus AgentTTL), whichever is later.
  - lost: stored, not removed, silent past the grace.
*/
func ExternalPresence(in *PresenceInput) map[string]ExternalAgentPresence {
	grace := in.Grace
	if grace <= 0 {
		grace = PresenceGrace
	}
	out := make(map[string]ExternalAgentPresence, len(in.External))
	for i := range in.Agents {
		if a := &in.Agents[i]; a.IsExternal() {
			out[a.ID] = ExternalAgentPresence{State: PresenceRegistered, Reason: whyRegistered, Agent: *a, Listed: true}
		}
	}
	for id := range in.External {
		if _, ok := out[id]; !ok {
			f := in.External[id]
			out[id] = decideExternal(id, &f, in, grace)
		}
	}
	return out
}

func decideExternal(id string, f *ExternalFact, in *PresenceInput, grace time.Duration) ExternalAgentPresence {
	p := ExternalAgentPresence{Agent: f.agent(id)}
	if !f.Removed.IsZero() {
		p.State, p.Reason, p.Since = PresenceDeparted, whyDeregistered, f.Removed
		p.Forget = !in.Now.Before(f.Removed.Add(ExternalForgetAfter))
		return p
	}
	seen := f.LastSeen
	if seen.IsZero() {
		// Only a hand-made fact has no sighting: count it from this leader's.
		seen = in.LeaderSyncedAt
	}
	silent := seen.Add(in.AgentTTL)
	p.GraceEnds = latest(in.LeaderSyncedAt, silent).Add(grace)
	if in.Now.Before(p.GraceEnds) {
		p.State, p.Reason = PresenceDeparted, whyGrace
		return p
	}
	p.State, p.Reason, p.Since = PresenceLost, whySilent, silent.Add(grace)
	p.Agent.Lost = true
	p.Listed = f.Address != "" && in.Now.Before(p.Since.Add(ExternalLostListed))
	p.Forget = !in.Now.Before(p.Since.Add(ExternalForgetAfter))
	return p
}

// agent is the stored external agent as a peer.
func (f *ExternalFact) agent(id string) model.AgentInfo {
	return model.AgentInfo{
		ID:          id,
		NodeName:    f.Node,
		PodIP:       f.Address,
		Zone:        f.Zone,
		Labels:      f.Labels,
		HTTPPort:    f.Ports[externalHTTPPort],
		UDPPort:     f.Ports[externalUDPPort],
		MetricsPort: f.Ports[externalMetricsPort],
	}
}

// externalFactOf is a registered external agent as the state keeps it, seen at seen.
func externalFactOf(a *model.AgentInfo, seen time.Time) ExternalFact {
	ports := map[string]int{}
	for key, port := range map[string]int{
		externalHTTPPort: a.HTTPPort, externalUDPPort: a.UDPPort, externalMetricsPort: a.MetricsPort,
	} {
		if port > 0 {
			ports[key] = port
		}
	}
	if len(ports) == 0 {
		ports = nil
	}
	return ExternalFact{
		Node: a.NodeName, Zone: a.Zone, Address: a.PodIP, Ports: ports, Labels: maps.Clone(a.Labels), LastSeen: seen,
	}
}

// externalSeenRefresh bounds how stale a registered external agent's stored sighting may get, and so
// how far off a later leader's lost time is.
const externalSeenRefresh = time.Hour

/*
externalCurrent reports whether the stored fact still describes the registration next would write:
the same agent, seen less than maxAge before. An external agent re-registers on every reconnect, and
each write is a ConfigMap update.
*/
func externalCurrent(cur, next *ExternalFact, maxAge time.Duration) bool {
	return cur.Node == next.Node && cur.Zone == next.Zone && cur.Address == next.Address &&
		maps.Equal(cur.Ports, next.Ports) && maps.Equal(cur.Labels, next.Labels) &&
		next.LastSeen.Sub(cur.LastSeen) < maxAge
}

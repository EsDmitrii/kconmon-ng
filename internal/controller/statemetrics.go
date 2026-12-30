package controller

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// node_agent's external label: a cluster node's agent, or a host behind the gateway.
const (
	externalFalse = "false"
	externalTrue  = "true"
)

/*
leaderSeries tracks what the leader exports of the presence gauges, so a removed node or a
relabelled zone can take its series with it and an unchanged node costs no write. Every write checks
leadership under mu and the demotion clears under mu after leadership is gone, so a refresh racing
the demotion cannot leave a series on the standby. External agents are kept apart (by their node
name), since a host may carry a cluster node's name.
*/
type leaderSeries struct {
	mu        sync.Mutex
	nodes     map[string]nodeSeries
	externals map[string]externalSeries
}

// externalSeries is what node_agent{external="true"} exports for one node name.
type externalSeries struct {
	zone  string
	state PresenceState
}

// nodeSeries is one node's exported values; agent says whether node_agent_pod exists, and node_agent
// too unless state is empty (withheld).
type nodeSeries struct {
	zone               string
	ready, schedulable bool
	agent              bool
	state              PresenceState
	pod                AgentPodState
	// departedSince is NodePresence.DepartedSince, zero for no series.
	departedSince time.Time
	maintenance   bool
	// started is the decision pod's latest container start (latestStart), zero for no series.
	started time.Time
}

func boolGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

/*
publishNodeState exports the nodes and, with pres, each node's agent presence, and with ext each
external agent's, from the one presence computation the peer view made. Without pres (degraded,
presence not on yet) the node gauges still come from the informer, and the agent gauges are not
exported at all: presence is unknown, and a guessed state would page. Likewise a node inside this
leader's sync grace (leader_sync) or its pod's first run (grace) gets its pod gauges but no
node_agent: the leader cannot tell yet whether the agent will speak, and a departed there would hold
back the alerts of a node that hung; the rules keep the last word meanwhile. nodes nil means the node
watcher's.
*/
func (c *Controller) publishNodeState(nodes []PresenceNode, pres map[string]NodePresence, ext map[string]ExternalAgentPresence) {
	s := &c.series
	s.mu.Lock()
	defer s.mu.Unlock()
	if !c.IsLeader() {
		return
	}
	if nodes == nil {
		if nw := c.nodeWatcher.Load(); nw != nil {
			nodes = nw.PresenceNodes()
		}
	}

	next := make(map[string]nodeSeries, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		np, ok := pres[n.Name]
		cur := nodeSeriesOf(n, &np, ok)
		next[n.Name] = cur
		prev, had := s.nodes[n.Name]
		if had && prev == cur {
			continue
		}
		if had && (prev.zone != cur.zone || (prev.agent && !cur.agent)) {
			c.deleteNodeSeries(n.Name, &prev)
		} else if had && prev.state != "" && cur.state == "" {
			c.deleteAgentState(n.Name, prev.zone)
		}
		if had && !prev.departedSince.IsZero() && cur.departedSince.IsZero() {
			c.metrics.NodeAgentDepartedSince.DeleteLabelValues(n.Name)
		}
		if had && !prev.started.IsZero() && cur.started.IsZero() {
			c.metrics.AgentContainerStarted.DeleteLabelValues(n.Name)
		}
		c.writeNodeSeries(n.Name, &cur)
	}
	for name, prev := range s.nodes {
		if _, ok := next[name]; !ok {
			c.deleteNodeSeries(name, &prev)
		}
	}
	s.nodes = next
	c.publishExternalsLocked(ext)
	c.writeInformerSyncedLocked()
}

// nodeFacts is what a replica exports of node_ready and node_schedulable.
type nodeFacts struct {
	mu    sync.Mutex
	nodes map[string]nodeFact
}

type nodeFact struct {
	zone               string
	ready, schedulable bool
}

/*
publishNodeFacts exports node_ready and node_schedulable from this replica's node informer, leader or
standby: a leader cut off from a node's pod network still has its peers' word through the standby's
facts. Only while the replica's own API reads work (nodeFactsFresh): a standby with a frozen cache
would hold node_ready at 1 under the rules' max over replicas and hide a NodeLost, so it deletes its
facts and writes them again on the next read that works.
*/
func (c *Controller) publishNodeFacts() {
	f := &c.facts
	f.mu.Lock()
	defer f.mu.Unlock()
	var nodes []PresenceNode
	if nw := c.nodeWatcher.Load(); nw != nil && c.nodeFactsFresh() {
		nodes = nw.PresenceNodes()
	}
	m := c.metrics
	next := make(map[string]nodeFact, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		cur := nodeFact{zone: n.Zone, ready: n.Ready, schedulable: n.Schedulable}
		next[n.Name] = cur
		prev, had := f.nodes[n.Name]
		if had && prev == cur {
			continue
		}
		if had && prev.zone != cur.zone {
			m.NodeReady.DeleteLabelValues(n.Name, prev.zone)
			m.NodeSchedulable.DeleteLabelValues(n.Name, prev.zone)
		}
		m.NodeReady.WithLabelValues(n.Name, cur.zone).Set(boolGauge(cur.ready))
		m.NodeSchedulable.WithLabelValues(n.Name, cur.zone).Set(boolGauge(cur.schedulable))
	}
	for name, prev := range f.nodes {
		if _, ok := next[name]; !ok {
			m.NodeReady.DeleteLabelValues(name, prev.zone)
			m.NodeSchedulable.DeleteLabelValues(name, prev.zone)
		}
	}
	f.nodes = next
}

// nodeFactsFresh is whether this replica read the Lease within a lease duration; always without an
// election, where the one replica has no Lease to read.
func (c *Controller) nodeFactsFresh() bool {
	d := c.leaseDuration.Load()
	return d == 0 || time.Since(time.Unix(0, c.leaseReadAt.Load())) <= time.Duration(d)
}

// nodeSeriesOf is what publishNodeState exports for one node, ok when presence decided it. The
// simulator's presence golden (TestPresenceGolden) checks this rule, so it lives apart from the gauges.
func nodeSeriesOf(n *PresenceNode, np *NodePresence, ok bool) nodeSeries {
	// Without presence (degraded) the order is unknown: cordoned and NotReady, as before 3.0.
	cur := nodeSeries{zone: n.Zone, ready: n.Ready, schedulable: n.Schedulable,
		maintenance: !n.Schedulable && !n.Ready}
	if ok {
		cur.maintenance = np.Maintenance
		cur.agent, cur.state, cur.pod = true, np.State, np.PodState
		cur.departedSince = np.DepartedSince
		if np.HasPod {
			cur.started = latestStart(&np.Pod)
		}
		if np.Withheld() {
			cur.state = ""
		}
	}
	return cur
}

// externalRank orders the states of external agents that share a node name: the liveliest speaks
// for the name, as when a host re-registers under a new hostname and its old id is still stored.
var externalRank = map[PresenceState]int{PresenceRegistered: 0, PresenceLost: 1, PresenceDeparted: 2}

// publishExternalsLocked exports node_agent{external="true"} one-hot per node name. Caller holds
// series.mu and has checked leadership.
func (c *Controller) publishExternalsLocked(ext map[string]ExternalAgentPresence) {
	s := &c.series
	next := make(map[string]externalSeries, len(ext))
	for _, id := range slices.Sorted(maps.Keys(ext)) {
		p := ext[id]
		node := p.Agent.NodeName
		if node == "" {
			continue
		}
		if cur, ok := next[node]; !ok || externalRank[p.State] < externalRank[cur.state] {
			next[node] = externalSeries{zone: p.Agent.Zone, state: p.State}
		}
	}
	m := c.metrics
	for node, cur := range next {
		prev, had := s.externals[node]
		if had && prev == cur {
			continue
		}
		if had && prev.zone != cur.zone {
			deleteExternalSeries(m.NodeAgent, node, prev.zone)
		}
		for _, st := range PresenceStates {
			m.NodeAgent.WithLabelValues(node, cur.zone, string(st), externalTrue).Set(boolGauge(st == cur.state))
		}
	}
	for node, prev := range s.externals {
		if _, ok := next[node]; !ok {
			deleteExternalSeries(m.NodeAgent, node, prev.zone)
		}
	}
	s.externals = next
}

func deleteExternalSeries(v *prometheus.GaugeVec, node, zone string) {
	for _, st := range PresenceStates {
		v.DeleteLabelValues(node, zone, string(st), externalTrue)
	}
}

func (c *Controller) writeNodeSeries(node string, v *nodeSeries) {
	m := c.metrics
	m.NodeMaintenance.WithLabelValues(node).Set(boolGauge(v.maintenance))
	if !v.agent {
		return
	}
	if v.state != "" {
		for _, st := range PresenceStates {
			m.NodeAgent.WithLabelValues(node, v.zone, string(st), externalFalse).Set(boolGauge(st == v.state))
		}
	}
	for _, st := range AgentPodStates {
		m.NodeAgentPod.WithLabelValues(node, string(st)).Set(boolGauge(st == v.pod))
	}
	if !v.departedSince.IsZero() {
		m.NodeAgentDepartedSince.WithLabelValues(node).Set(unixSeconds(v.departedSince))
	}
	if !v.started.IsZero() {
		m.AgentContainerStarted.WithLabelValues(node).Set(unixSeconds(v.started))
	}
}

// unixSeconds is t as a timestamp gauge value, sub-second precision kept.
func unixSeconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func (c *Controller) deleteAgentState(node, zone string) {
	for _, st := range PresenceStates {
		c.metrics.NodeAgent.DeleteLabelValues(node, zone, string(st), externalFalse)
	}
}

func (c *Controller) deleteNodeSeries(node string, v *nodeSeries) {
	m := c.metrics
	m.NodeMaintenance.DeleteLabelValues(node)
	if !v.agent {
		return
	}
	c.deleteAgentState(node, v.zone)
	for _, st := range AgentPodStates {
		m.NodeAgentPod.DeleteLabelValues(node, string(st))
	}
	m.NodeAgentDepartedSince.DeleteLabelValues(node)
	m.AgentContainerStarted.DeleteLabelValues(node)
}

// publishDegraded exports the degraded reason one-hot, all zeros for "".
func (c *Controller) publishDegraded(reason string) {
	s := &c.series
	s.mu.Lock()
	defer s.mu.Unlock()
	if !c.IsLeader() {
		return
	}
	for _, r := range degradedReasons {
		c.metrics.ControllerDegraded.WithLabelValues(r).Set(boolGauge(r == reason))
	}
}

func (c *Controller) publishInformerSynced() {
	s := &c.series
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.IsLeader() {
		c.writeInformerSyncedLocked()
	}
}

func (c *Controller) writeInformerSyncedLocked() {
	nw, pw := c.nodeWatcher.Load(), c.podWatcher.Load()
	// A synced informer refused since its last word has a frozen cache: not synced to the rules.
	c.metrics.ControllerInformerSynced.WithLabelValues("nodes").Set(boolGauge(nw != nil && nw.HasSynced() && !nw.forbidden()))
	c.metrics.ControllerInformerSynced.WithLabelValues("pods").Set(boolGauge(pw != nil && pw.HasSynced() && !pw.forbidden()))
}

// clearLeaderSeries deletes every series only the leader exports, the state store's errors included.
// The node facts stay: every replica exports them (publishNodeFacts).
func (c *Controller) clearLeaderSeries() {
	s := &c.series
	s.mu.Lock()
	defer s.mu.Unlock()
	m := c.metrics
	m.NodeAgent.Reset()
	m.NodeAgentPod.Reset()
	m.NodeAgentDepartedSince.Reset()
	m.AgentContainerStarted.Reset()
	m.NodeMaintenance.Reset()
	m.ControllerInformerSynced.Reset()
	m.ControllerDegraded.Reset()
	m.ControllerStateStoreErrors.Reset()
	m.ControllerKeptOverflow.Reset()
	s.nodes = nil
	s.externals = nil
}

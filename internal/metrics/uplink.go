package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

/*
UplinkMetrics are the uplink checker's series: per agent, never per pair, so every
agent.metrics.detail mode keeps them (zone-only drops by destination_node, which none carries).
Packet counters are written only from a counted burst, so a target that never had one (undiscovered,
socket denied, an anchor that never answered) has no counter series at all, and a near bucket with no
near peer is absent rather than zero: the rules read absence as "no such data".
*/
type UplinkMetrics struct {
	PacketsSent       *prometheus.CounterVec
	PacketsReceived   *prometheus.CounterVec
	PeerPacketsSent   *prometheus.CounterVec
	PeerPacketsRecv   *prometheus.CounterVec
	TargetInfo        *prometheus.GaugeVec
	BurstsDropped     *prometheus.CounterVec
	ExternalVia       *prometheus.GaugeVec
	mu                sync.Mutex
	info              map[string]prometheus.Labels // target -> the info labels last set
	via               map[string]prometheus.Labels // external target -> the via labels last set
	droppedPreinitFor string
}

func newUplinkMetrics(prefix string, factory promauto.Factory) *UplinkMetrics {
	targetLabels := []string{"source_node", "source_zone", "target", "target_kind"}
	peerScopeLabels := []string{"source_node", "source_zone", "peer_scope"}
	return &UplinkMetrics{
		PacketsSent: factory.NewCounterVec(prometheus.CounterOpts{
			Name: prefix + "_uplink_packets_sent_total",
			Help: "ICMP echoes this agent sent to an uplink target (target_kind gateway: the first router past the node; anchor: a configured address past it), from counted bursts only",
		}, targetLabels),
		PacketsReceived: factory.NewCounterVec(prometheus.CounterOpts{
			Name: prefix + "_uplink_packets_received_total",
			Help: "ICMP echo replies this agent received from an uplink target inside its burst's deadline",
		}, targetLabels),
		PeerPacketsSent: factory.NewCounterVec(prometheus.CounterOpts{
			Name: prefix + "_peer_packets_sent_total",
			Help: "UDP burst and ICMP packets this agent sent to peers, by peer_scope: near (the peer's uplink gateway is this node's) or far; lost peers excluded",
		}, peerScopeLabels),
		PeerPacketsRecv: factory.NewCounterVec(prometheus.CounterOpts{
			Name: prefix + "_peer_packets_received_total",
			Help: "UDP burst and ICMP packets that came back from peers, by peer_scope as peer_packets_sent_total",
		}, peerScopeLabels),
		TargetInfo: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: prefix + "_uplink_target_info",
			Help: "1 for each uplink target of this agent: its address, how it was found (route, trace, off; static for anchors) and its state (ok, undiscovered, socket_denied, never_answered)",
		}, []string{"source_node", "target", "target_kind", "address", "discovery", "state"}),
		BurstsDropped: factory.NewCounterVec(prometheus.CounterOpts{
			Name: prefix + "_uplink_bursts_dropped_total",
			Help: "Uplink bursts thrown away whole instead of counted, by reason (late: a send slot or the reply wait slipped by more than 5 packet gaps, the agent could not run)",
		}, []string{"source_node", "reason"}),
		ExternalVia: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: prefix + "_external_target_via",
			Help: "1 for each external target whose path this agent knows: via=gateway when its first router is the uplink gateway, local when the node reaches it without it",
		}, []string{"source_node", "target", "via"}),
		info: make(map[string]prometheus.Labels),
		via:  make(map[string]prometheus.Labels),
	}
}

// Record writes one uplink round of node in zone.
func (u *UplinkMetrics) Record(node, zone string, d *model.UplinkDetails) {
	if d == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.droppedPreinitFor != node {
		u.droppedPreinitFor = node
		u.BurstsDropped.WithLabelValues(node, model.UplinkDropLate)
	}
	current := make(map[string]bool, len(d.Targets))
	for i := range d.Targets {
		t := &d.Targets[i]
		current[t.Name] = true
		labels := prometheus.Labels{
			"source_node": node, "target": t.Name, "target_kind": t.Kind,
			"address": t.Address, "discovery": t.Discovery, "state": t.State,
		}
		if prev, ok := u.info[t.Name]; ok && !sameLabels(prev, labels) {
			u.TargetInfo.Delete(prev)
		}
		u.info[t.Name] = labels
		u.TargetInfo.With(labels).Set(1)
		if t.Dropped != "" {
			u.BurstsDropped.WithLabelValues(node, t.Dropped).Inc()
		}
		if t.Counted {
			u.PacketsSent.WithLabelValues(node, zone, t.Name, t.Kind).Add(float64(t.Sent))
			u.PacketsReceived.WithLabelValues(node, zone, t.Name, t.Kind).Add(float64(t.Received))
		}
	}
	// A target the config no longer has (an anchor removed by a reload) leaves the info series.
	for name, prev := range u.info {
		if !current[name] {
			u.TargetInfo.Delete(prev)
			delete(u.info, name)
		}
	}
	// The round lists every external target whose path is known; the rest have no via series.
	known := make(map[string]bool, len(d.Via))
	for _, v := range d.Via {
		known[v.Target] = true
		labels := prometheus.Labels{"source_node": node, "target": v.Target, "via": v.Via}
		if prev, ok := u.via[v.Target]; ok && !sameLabels(prev, labels) {
			u.ExternalVia.Delete(prev)
		}
		u.via[v.Target] = labels
		u.ExternalVia.With(labels).Set(1)
	}
	for name, prev := range u.via {
		if !known[name] {
			u.ExternalVia.Delete(prev)
			delete(u.via, name)
		}
	}
}

// AddPeerPackets counts one peer probe's packets into its scope's bucket.
func (u *UplinkMetrics) AddPeerPackets(node, zone, scope string, sent, received int) {
	u.PeerPacketsSent.WithLabelValues(node, zone, scope).Add(float64(sent))
	u.PeerPacketsRecv.WithLabelValues(node, zone, scope).Add(float64(received))
}

// Forget drops the info series of a checker a reload switched off; the counters stay, as every
// plane's do (ForgetPlane), and only stop growing.
func (u *UplinkMetrics) Forget() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.TargetInfo.Reset()
	u.info = make(map[string]prometheus.Labels)
	u.ExternalVia.Reset()
	u.via = make(map[string]prometheus.Labels)
}

func sameLabels(a, b prometheus.Labels) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

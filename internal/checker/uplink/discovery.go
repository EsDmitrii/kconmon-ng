package uplink

import (
	"net/netip"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// Discovery modes (checkers.uplink.gateway.discovery). auto is route under hostNetwork and trace in
// the pod network; the effective one is the discovery label of the gateway's info series.
const (
	DiscoveryAuto  = "auto"
	DiscoveryRoute = "route"
	DiscoveryTrace = "trace"
	DiscoveryOff   = "off"
	// DiscoveryStatic labels the anchors' info series: configured, never discovered.
	DiscoveryStatic = "static"
)

// Rediscovery cadence. A known gateway is looked up again every rediscoverEvery; while there is none,
// or while a new address waits for its second agreeing walk, every retryEvery.
const (
	rediscoverEvery = 10 * time.Minute
	retryEvery      = time.Minute
)

// walkMaxTTL is how far the pod-network walk looks for the first router past the node.
const walkMaxTTL = 4

// selfSet is what a walk's hop may not be: this node, or the pod's own gateway inside the node.
type selfSet struct {
	hostIPs    []netip.Addr
	podGateway netip.Addr
	// firstHopIsNode: the walk starts in a pod network namespace, so TTL 1 is the node whatever
	// address it answers from (cilium_host, flannel.1, tunl0, a vxlan device), none of which the
	// agent can list from inside the pod.
	firstHopIsNode bool
}

func (s *selfSet) is(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLinkLocalUnicast() || a.IsLoopback() || a.IsUnspecified() {
		return true
	}
	if s.podGateway.IsValid() && a == s.podGateway.Unmap() {
		return true
	}
	for _, h := range s.hostIPs {
		if a == h.Unmap() {
			return true
		}
	}
	return false
}

/*
pickGateway is the first answering hop of a walk that is not self: the first router past the node.
hops holds one address per TTL from 1, the zero Addr for a hop that stayed silent. A silent hop 1 (an
eBPF datapath that drops TTL 1 without an ICMP) is skipped like a self hop, so the first answering
non-self hop is still the first router. From a pod, hop 1 and any later hop with its address are the
node. ok is false when no hop qualifies: the walk heard nothing usable.
*/
func pickGateway(hops []netip.Addr, self *selfSet) (netip.Addr, bool) {
	var node netip.Addr
	if self.firstHopIsNode && len(hops) > 0 {
		node = hops[0].Unmap()
	}
	for _, h := range hops {
		if !h.IsValid() || self.is(h) || (node.IsValid() && h.Unmap() == node) {
			continue
		}
		return h.Unmap(), true
	}
	return netip.Addr{}, false
}

/*
gatewayState is the gateway across rediscoveries. A new address replaces the current one only after
two walks in a row agree on it, and a walk that hears nothing changes nothing: during an uplink outage
the walk is silent, and the gateway must not vanish or flap in the middle of the episode the uplink
series exist to show.
*/
type gatewayState struct {
	current   netip.Addr
	candidate netip.Addr
	next      time.Time
}

// due reports whether a walk is due at now.
func (g *gatewayState) due(now time.Time) bool { return !now.Before(g.next) }

// observe takes one walk's answer (ok false: it heard nothing) and schedules the next walk.
func (g *gatewayState) observe(now time.Time, found netip.Addr, ok bool) {
	switch {
	case !ok:
		// Nothing heard: keep what there is; the pending candidate is not confirmed by silence.
	case !g.current.IsValid():
		g.current, g.candidate = found, netip.Addr{}
	case found == g.current:
		g.candidate = netip.Addr{}
	case found == g.candidate:
		g.current, g.candidate = found, netip.Addr{}
	default:
		g.candidate = found
	}
	every := rediscoverEvery
	if !g.current.IsValid() || g.candidate.IsValid() {
		every = retryEvery
	}
	g.next = now.Add(every)
}

// PeerScope is the bucket a peer's packets go to: near when the peer's gateway is this node's own
// (its segment), far otherwise. A peer with no known gateway (undiscovered, an older agent or
// controller) and every peer while this node's gateway is unknown are far: without a gateway there is
// no segment to be in.
func PeerScope(own, peer string) string {
	if own != "" && own == peer {
		return model.PeerScopeNear
	}
	return model.PeerScopeFar
}

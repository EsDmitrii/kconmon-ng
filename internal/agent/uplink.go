package agent

import (
	"net/netip"
	"os"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/checker/uplink"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// hostIPsEnv is the node's addresses (status.hostIPs, comma-separated), set by the chart.
const hostIPsEnv = "KCONMON_NG_HOST_IPS"

// uplinkEnv reads where the agent runs: the uplink checker's self rules and its discovery default.
// An agent without a pod (a bare host) is in the host's own namespace, as under hostNetwork.
func uplinkEnv() uplink.Env {
	return uplink.Env{
		HostNetwork: os.Getenv("KCONMON_NG_HOST_NETWORK") == "true" || os.Getenv("KCONMON_NG_POD_NAME") == "",
		HostIPs:     uplink.ParseHostIPs(os.Getenv(hostIPsEnv)),
	}
}

// newUplinkChecker builds checkers.uplink; the loader validated every anchor address.
func newUplinkChecker(c *config.UplinkCheckerConfig) *uplink.Checker {
	anchors := make([]uplink.Anchor, 0, len(c.Anchors))
	for _, a := range c.Anchors {
		if addr, err := netip.ParseAddr(a.Address); err == nil {
			anchors = append(anchors, uplink.Anchor{Name: a.Name, Address: addr.Unmap()})
		}
	}
	return uplink.New(uplink.Config{
		Interval:     c.Interval,
		Packets:      c.Packets,
		PacketGap:    c.PacketGap,
		ProbeTimeout: c.ProbeTimeout,
		Discovery:    c.Gateway.Discovery,
		Anchors:      anchors,
	}, uplinkEnv())
}

// uplinkOf is the uplink checker of a probe set, nil when it is off.
func uplinkOf(checkers map[model.CheckType]checker.Checker) *uplink.Checker {
	c, _ := checkers[model.CheckUplink].(*uplink.Checker)
	return c
}

/*
hostIPFor is the node address the agent registers (AgentMeta.host_ip), where a peer's trace toward
this node goes: the first of status.hostIPs, else the advertised address when that is the node's own
(hostNetwork, or a bare-host agent), else unknown.
*/
func hostIPFor(advertised string, hostNetwork, external bool) string {
	if ips := uplink.ParseHostIPs(os.Getenv(hostIPsEnv)); len(ips) > 0 {
		return ips[0].String()
	}
	if hostNetwork || external {
		return advertised
	}
	return ""
}

/*
countPeerPackets puts one delivered udp or icmp probe of peer into the near or far bucket. A lost
peer is left out of both: a hung node's silence must not read as a loss between segments on its
probers. Nothing is counted while the uplink checker is off, or for a probe that never got a packet
out (no details).
*/
func (s *Scheduler) countPeerPackets(peer *checker.Target, r *model.CheckResult) {
	gateway := s.uplinkGateway.Load()
	m := s.getSelfMetrics()
	if gateway == nil || m == nil || peer.Lost {
		return
	}
	var sent, received int
	switch d := r.Details.(type) {
	case *model.UDPDetails:
		if r.Type != model.CheckUDP || d == nil {
			return
		}
		sent, received = d.PacketsSent, d.PacketsRecv
	case *model.ICMPDetails:
		if r.Type != model.CheckICMP || d == nil {
			return
		}
		sent = 1
		if r.Success {
			received = 1
		}
	default:
		return
	}
	if sent <= 0 {
		return
	}
	m.Uplink.AddPeerPackets(r.Source, r.SourceZone, uplink.PeerScope((*gateway)(), peer.Gateway), sent, received)
}

// SetUplinkChecker installs the uplink checker the buckets, the gateway report and the external
// paths read; nil when off.
func (s *Scheduler) SetUplinkChecker(c *uplink.Checker) {
	s.uplinkChecker.Store(c)
	if c == nil {
		s.uplinkGateway.Store(nil)
		return
	}
	s.setUplinkGateway(c.Gateway)
}

// observeLocal takes what the episode trigger and the uplink checker read off a local round.
func (s *Scheduler) observeLocal(r *model.CheckResult) {
	s.observeExternal(r)
	s.observeUplinkTrace(r)
}

// observeUplinkTrace feeds the episode trigger with the counted uplink bursts: a lossy gateway or
// anchor opens an episode like a lossy peer (uplink card 4.3).
func (s *Scheduler) observeUplinkTrace(r *model.CheckResult) {
	d, ok := r.Details.(*model.UplinkDetails)
	if !ok || r.Type != model.CheckUplink {
		return
	}
	s.mu.RLock()
	t := s.traces
	s.mu.RUnlock()
	if t == nil {
		return
	}
	for i := range d.Targets {
		tg := &d.Targets[i]
		if !tg.Counted || tg.Sent <= 0 {
			continue
		}
		kind := traceKindAnchor
		if tg.Kind == model.UplinkKindGateway {
			kind = traceKindGateway
		}
		t.observePackets(traceTarget{Kind: kind, Name: tg.Name, Address: tg.Address}, tg.Sent, tg.Sent-tg.Received)
	}
}

// wireUplinkTraces lets the episode tracer place a peer in its segment: near when the peer's
// gateway is this node's. Called before Run.
func (s *Scheduler) wireUplinkTraces(t *episodeTracer) {
	if t == nil {
		return
	}
	t.peerScope = func(p *checker.Target) string { return uplink.PeerScope(s.UplinkGateway(), p.Gateway) }
}

// observeExternal hands the addresses an external round probed to the uplink checker, which works
// out whether each target lies behind the gateway (kconmon_ng_external_target_via).
func (s *Scheduler) observeExternal(r *model.CheckResult) {
	uc := s.uplinkChecker.Load()
	details, ok := r.Details.([]model.ExternalDetails)
	if uc == nil || !ok || r.Type != model.CheckExternal {
		return
	}
	for i := range details {
		if a, err := netip.ParseAddr(details[i].Address); err == nil {
			uc.ObserveExternal(details[i].Name, a)
		}
	}
}

func (s *Scheduler) setUplinkGateway(fn func() string) { s.uplinkGateway.Store(&fn) }

// UplinkGateway is the gateway the uplink checker discovered, "" while undiscovered or off.
func (s *Scheduler) UplinkGateway() string {
	if fn := s.uplinkGateway.Load(); fn != nil {
		return (*fn)()
	}
	return ""
}

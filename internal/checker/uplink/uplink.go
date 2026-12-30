// Package uplink is the agent's uplink checker: ICMP echo bursts to the first router past the node
// (found, not configured) and to configured anchors, so a loss can be placed on the node's uplink, past
// its gateway, or inside the cluster. It needs no capability: the bursts use the unprivileged ping
// socket, the gateway comes from a netlink route lookup (host network) or a short walk on the trace
// engine's socket (pod network).
package uplink

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// Anchor is a fixed address past the uplink, named for its labels; it never pages by itself.
type Anchor struct {
	Name    string
	Address netip.Addr
}

// Config is checkers.uplink.
type Config struct {
	Interval     time.Duration
	Packets      int
	PacketGap    time.Duration
	ProbeTimeout time.Duration
	Discovery    string
	Anchors      []Anchor
}

// Env is what the checker knows of where it runs.
type Env struct {
	// HostNetwork: the agent shares the node's network namespace: a hostNetwork pod
	// (KCONMON_NG_HOST_NETWORK) or an agent on a bare host. Otherwise it is in a pod network, where the
	// first hop of any path is the node.
	HostNetwork bool
	// HostIPs are the node's addresses (status.hostIPs, KCONMON_NG_HOST_IPS): never the gateway.
	HostIPs []netip.Addr
}

// ParseHostIPs reads KCONMON_NG_HOST_IPS, the downward API's comma-separated status.hostIPs; what does
// not parse is skipped.
func ParseHostIPs(s string) []netip.Addr {
	var out []netip.Addr
	for f := range strings.SplitSeq(s, ",") {
		if a, err := netip.ParseAddr(strings.TrimSpace(f)); err == nil {
			out = append(out, a.Unmap())
		}
	}
	return out
}

// Default walk destinations when no anchor is configured: documentation addresses, never answered,
// routed along the default route as far as the first routers.
var (
	walkDst4 = netip.MustParseAddr("192.0.2.1")
	walkDst6 = netip.MustParseAddr("2001:db8::1")
)

// Checker is the uplink checker. One round (Check) rediscovers the gateway when due and sends one
// burst to every target at once.
type Checker struct {
	cfg  Config
	env  Env
	mode string

	clk clock
	// burst, walk and route touch the network; the tests replace them.
	burst func(ctx context.Context, dst netip.Addr) (burstResult, error)
	walk  func(ctx context.Context, dst netip.Addr) ([]netip.Addr, error)
	route func(dst netip.Addr) (netip.Addr, error)

	mu sync.Mutex
	gw gatewayState
	// answered holds the anchors that answered this agent at least once since it started; one that
	// never did (no egress, a policy that blocks it from the first probe) is not used.
	answered map[string]bool
	// deniedUntil: the ping socket answered EACCES; nothing is probed before it.
	deniedUntil time.Time
	deniedOnce  bool
	// via holds the external targets' paths (via.go).
	via map[string]*viaEntry

	gateway atomic.Pointer[string]
}

// New returns the checker for cfg in env.
func New(cfg Config, env Env) *Checker { //nolint:gocritic // hugeParam: built once per reload
	c := &Checker{
		cfg:      cfg,
		env:      env,
		mode:     effectiveDiscovery(cfg.Discovery, env.HostNetwork),
		clk:      realClock{},
		walk:     traceWalk,
		route:    routeGateway,
		answered: make(map[string]bool),
	}
	shape := burstShape{packets: cfg.Packets, gap: cfg.PacketGap, timeout: cfg.ProbeTimeout}
	c.burst = func(ctx context.Context, dst netip.Addr) (burstResult, error) {
		return runBurst(ctx, openPing, realClock{}, dst, shape)
	}
	empty := ""
	c.gateway.Store(&empty)
	return c
}

func effectiveDiscovery(mode string, hostNetwork bool) string {
	if mode == DiscoveryAuto || mode == "" {
		if hostNetwork {
			return DiscoveryRoute
		}
		return DiscoveryTrace
	}
	return mode
}

// Name is the check type.
func (c *Checker) Name() model.CheckType { return model.CheckUplink }

// Gateway is the gateway in force, "" while undiscovered; the agent reports it to the controller.
func (c *Checker) Gateway() string { return *c.gateway.Load() }

// Discovery is the effective discovery mode: route, trace or off.
func (c *Checker) Discovery() string { return c.mode }

// Check runs one round. It always succeeds: a lost packet is a measurement, not a failed check.
func (c *Checker) Check(ctx context.Context, _ checker.Target) model.CheckResult { //nolint:gocritic // hugeParam: the Checker interface
	start := c.clk.now()
	c.discover(ctx)

	targets := c.targets()
	out := make([]model.UplinkTarget, len(targets))
	var wg sync.WaitGroup
	for i := range targets {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out[i] = c.probe(ctx, targets[i])
		}(i)
	}
	// Beside the bursts: a path walk takes as long as a burst's wait.
	via := c.classifyVia(ctx)
	wg.Wait()
	return model.CheckResult{
		Type:      model.CheckUplink,
		Timestamp: start,
		Success:   true,
		Duration:  c.clk.now().Sub(start),
		Details:   &model.UplinkDetails{Targets: out, Via: via},
	}
}

type target struct {
	name, kind, discovery string
	addr                  netip.Addr
}

func (c *Checker) targets() []target {
	out := make([]target, 0, 1+len(c.cfg.Anchors))
	c.mu.Lock()
	gw := c.gw.current
	c.mu.Unlock()
	out = append(out, target{name: model.UplinkGatewayTarget, kind: model.UplinkKindGateway, discovery: c.mode, addr: gw})
	for _, a := range c.cfg.Anchors {
		out = append(out, target{name: a.Name, kind: model.UplinkKindAnchor, discovery: DiscoveryStatic, addr: a.Address})
	}
	return out
}

func (c *Checker) probe(ctx context.Context, t target) model.UplinkTarget {
	r := model.UplinkTarget{Name: t.name, Kind: t.kind, Discovery: t.discovery, State: model.UplinkStateOK}
	if !t.addr.IsValid() {
		r.State = model.UplinkStateUndiscovered
		return r
	}
	r.Address = t.addr.String()
	if c.denied() {
		r.State = model.UplinkStateSocketDenied
		return r
	}
	res, err := c.burst(ctx, t.addr)
	switch {
	case errors.Is(err, syscall.EACCES):
		c.deny()
		r.State = model.UplinkStateSocketDenied
		return r
	case err != nil:
		slog.Debug("uplink burst not run", "target", t.name, "error", err)
		return r
	case res.late:
		r.Dropped = model.UplinkDropLate
		return r
	}
	if t.kind == model.UplinkKindAnchor {
		c.mu.Lock()
		if res.received > 0 {
			c.answered[t.name] = true
		}
		ever := c.answered[t.name]
		c.mu.Unlock()
		if !ever {
			r.State = model.UplinkStateNeverAnswered
			return r
		}
	}
	r.Counted, r.Sent, r.Received = true, res.sent, res.received
	return r
}

func (c *Checker) denied() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clk.now().Before(c.deniedUntil)
}

// deny stops the bursts for a rediscovery period: ping_group_range excludes the agent's GID. Logged
// once per process; the info series carries the state from here on.
func (c *Checker) deny() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deniedUntil = c.clk.now().Add(rediscoverEvery)
	if !c.deniedOnce {
		c.deniedOnce = true
		slog.Warn("uplink probes are off: the ICMP ping socket is denied (net.ipv4.ping_group_range excludes the agent's group); "+
			"the uplink locus is absent on this node", "hostNetwork", c.env.HostNetwork)
	}
}

// walkDestination is the first anchor of the node's family (that of its first address), else a
// documentation address of that family: one gateway per node, never per family.
func (c *Checker) walkDestination() netip.Addr {
	v6 := len(c.env.HostIPs) > 0 && c.env.HostIPs[0].Is6()
	for _, a := range c.cfg.Anchors {
		if a.Address.Is6() == v6 {
			return a.Address
		}
	}
	if v6 {
		return walkDst6
	}
	return walkDst4
}

// discover looks the gateway up when a walk is due; see gatewayState for when its answer counts.
func (c *Checker) discover(ctx context.Context) {
	if c.mode == DiscoveryOff {
		return
	}
	now := c.clk.now()
	c.mu.Lock()
	due := c.gw.due(now)
	c.mu.Unlock()
	if !due {
		return
	}
	found, ok := c.lookup(ctx)
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	before := c.gw.current
	c.gw.observe(c.clk.now(), found, ok)
	after := c.gw.current
	c.mu.Unlock()
	if after != before {
		s := after.String()
		c.gateway.Store(&s)
		slog.Info("uplink gateway discovered", "gateway", s, "previous", before, "discovery", c.mode)
	}
}

func (c *Checker) lookup(ctx context.Context) (netip.Addr, bool) {
	dst := c.walkDestination()
	if c.mode == DiscoveryRoute {
		gw, err := c.route(dst)
		if err != nil {
			slog.Debug("uplink gateway route lookup failed", "destination", dst, "error", err)
			return netip.Addr{}, false
		}
		return gw, gw.IsValid()
	}
	// The pod's own gateway (169.254.1.1, cilium_host) answers inside the node: self, like the
	// node's addresses. A failed lookup leaves the address rules alone.
	podGateway, _ := c.route(dst)
	hops, err := c.walk(ctx, dst)
	if err != nil {
		slog.Debug("uplink gateway walk failed", "destination", dst, "error", err)
		return netip.Addr{}, false
	}
	// The walk may reach the anchor before any router answers.
	for i, hop := range hops {
		if hop.Unmap() == dst.Unmap() {
			hops = hops[:i]
			break
		}
	}
	return pickGateway(hops, c.selfOf(podGateway))
}

// selfOf is the walk's self set: the node's addresses, the pod's gateway and, from a pod, hop 1.
func (c *Checker) selfOf(podGateway netip.Addr) *selfSet {
	return &selfSet{hostIPs: c.env.HostIPs, podGateway: podGateway, firstHopIsNode: !c.env.HostNetwork}
}

// walkConfig is the pod-network walk: TTL 1..4, two cycles, small probes.
var walkConfig = trace.Config{MaxHops: walkMaxTTL, Cycles: 2, Interval: 500 * time.Millisecond, Size: 64, Timeout: time.Second}

// traceWalk walks TTL 1..walkMaxTTL toward dst on the trace engine's socket and returns one address
// per TTL, the zero Addr where the hop stayed silent.
func traceWalk(ctx context.Context, dst netip.Addr) ([]netip.Addr, error) {
	res, err := trace.New().Run(ctx, dst, walkConfig)
	hops := make([]netip.Addr, walkMaxTTL)
	heard := false
	for i := range res.Hops {
		h := &res.Hops[i]
		if h.Received == 0 || h.Number < 1 || h.Number > walkMaxTTL {
			continue
		}
		if a, perr := netip.ParseAddr(h.Address); perr == nil {
			hops[h.Number-1] = a
			heard = true
		}
	}
	if err != nil && !heard {
		return nil, err
	}
	return hops, nil
}

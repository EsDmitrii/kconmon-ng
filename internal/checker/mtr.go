package checker

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// mtrCycles is the length of a trace through MTRChecker (on-demand and the reactive trace): ten
// cycles of the trace engine, about twelve seconds with the probe timeout.
const mtrCycles = 10

type MTRChecker struct {
	maxHops  int
	timeout  time.Duration
	cooldown time.Duration
	cycles   int
	interval time.Duration
	tracer   *trace.Tracer

	mu      sync.Mutex
	lastRun map[string]time.Time
}

// NewMTRChecker traces with the unprivileged engine (internal/checker/trace): maxHops TTLs, timeout
// per probe, cooldown per source-destination pair for TryAcquire.
func NewMTRChecker(maxHops int, timeout, cooldown time.Duration) *MTRChecker {
	return &MTRChecker{
		maxHops:  min(maxHops, trace.MaxHops),
		timeout:  timeout,
		cooldown: cooldown,
		cycles:   mtrCycles,
		interval: time.Second,
		tracer:   trace.New(),
		lastRun:  make(map[string]time.Time),
	}
}

func (c *MTRChecker) Name() model.CheckType {
	return model.CheckMTR
}

// TryAcquire checks whether MTR can run for the given source-destination pair and.
func (c *MTRChecker) TryAcquire(source, destination string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	key := source + "->" + destination
	if last, ok := c.lastRun[key]; ok && time.Since(last) < c.cooldown {
		return false
	}

	for k, t := range c.lastRun {
		if time.Since(t) >= c.cooldown {
			delete(c.lastRun, k)
		}
	}

	c.lastRun[key] = time.Now()
	return true
}

func (c *MTRChecker) Check(ctx context.Context, target Target) model.CheckResult { //nolint:gocritic // hugeParam: Target is a VALUE by design -- a checker must not be able to mutate the caller's copy, and one 80-byte copy per probe is nothing next to the probe itself
	return c.CheckCycles(ctx, target, 0)
}

// CheckCycles is Check with cycles cycles (an on-demand request that asks for more than the
// default); cycles <= 0 keeps the default.
func (c *MTRChecker) CheckCycles(ctx context.Context, target Target, cycles int) model.CheckResult { //nolint:gocritic // hugeParam: as Check
	if cycles <= 0 {
		cycles = c.cycles
	}
	// Every other checker fills Duration; MTR did not, so a SUCCESSFUL trace
	// reached the console as durationNs 0 while a failed one carried the
	// console's own wall clock (the runner's error branch measures it there).
	// The whole trace is what a traceroute takes -- per-hop RTTs are their own
	// field and are not summed into this.
	start := time.Now()
	result := model.CheckResult{
		Type:      model.CheckMTR,
		Timestamp: start,
	}

	ip, err := netip.ParseAddr(target.PodIP)
	if err != nil {
		result.Error = fmt.Sprintf("invalid IP: %s", target.PodIP)
		result.Duration = time.Since(start)
		return result
	}

	cfg := trace.DefaultConfig()
	cfg.MaxHops = c.maxHops
	cfg.Cycles = cycles
	cfg.Interval = c.interval
	cfg.Timeout = c.timeout
	res, runErr := c.tracer.Run(ctx, ip, cfg)
	if runErr != nil && len(res.Hops) == 0 {
		result.Error = fmt.Sprintf("MTR traceroute: %v", runErr)
		result.Duration = time.Since(start)
		return result
	}

	hops := trimTrailingSilentHops(mtrHops(ctx, res.Hops))
	details := &model.MTRDetails{
		Target:  target.PodIP,
		Hops:    hops,
		Reached: res.Reached,
		Mode:    res.Mode,
		Cycles:  res.Cycles,
		Size:    res.Size,
	}

	/* Success means the DESTINATION answered. A trace that ran out of TTLs in silence used to be
	   reported exactly like one that arrived — and MTR fires when a pair is already failing, so the
	   one measurement taken during an incident was the one that claimed everything was fine. */
	result.Success = res.Reached && runErr == nil
	switch {
	case runErr != nil:
		result.Error = fmt.Sprintf("MTR traceroute cut after %d of %d cycles: %v", res.Cycles, cycles, runErr)
	case !res.Reached:
		result.Error = fmt.Sprintf("MTR: %s did not answer within %d hops (%s)",
			target.PodIP, c.maxHops, lastAnsweringHop(hops))
	}
	result.Details = details
	result.Duration = time.Since(start)

	slog.Info("MTR trace completed",
		"target", target.PodIP,
		"hops", len(hops),
		"reached", res.Reached,
		"mode", res.Mode,
		"cycles", res.Cycles,
		"targetNode", target.NodeName,
	)

	return result
}

// hopLookupTimeout bounds the reverse lookup of ONE hop; see its use.
const hopLookupTimeout = 500 * time.Millisecond

// mtrHops maps the engine's hops onto the result's: RTT is mtr's Avg, a hop that never answered
// is "*" with loss 1.
func mtrHops(ctx context.Context, in []model.TraceHop) []model.MTRHop {
	out := make([]model.MTRHop, 0, len(in))
	for i := range in {
		h := &in[i]
		hop := model.MTRHop{
			Number:    h.Number,
			IP:        "*",
			LossRatio: 1.0,
			Sent:      h.Sent,
		}
		if h.Address != "" {
			hop.IP = h.Address
			hop.LossRatio = h.LossRatio
			hop.RTT = h.Avg
			hop.Received = h.Received
			hop.Last, hop.Best, hop.Worst, hop.StDev = h.Last, h.Best, h.Worst, h.StDev
			hop.Others = h.Others
			/* The reverse lookup gets its OWN small budget. It is a network call per answering hop,
			   and on the default resolver an unreachable CoreDNS means the resolv.conf ladder. The
			   address is the reading; the name is a courtesy. */
			lookupCtx, cancelLookup := context.WithTimeout(ctx, hopLookupTimeout)
			names, _ := net.DefaultResolver.LookupAddr(lookupCtx, h.Address)
			cancelLookup()
			if len(names) > 0 {
				hop.Hostname = names[0]
			}
		}
		out = append(out, hop)
	}
	return out
}

/*
trimTrailingSilentHops drops the run of unanswered hops at the END of an incomplete trace.

Only the tail: a "*" with an answer after it is a real router that did not reply, and dropping it
would renumber everything behind it. A "*" with nothing after it is the tracer counting its own
TTLs, and kconmon_ng_mtr_hops is published from len(hops).
*/
func trimTrailingSilentHops(hops []model.MTRHop) []model.MTRHop {
	end := len(hops)
	for end > 0 {
		h := hops[end-1]
		if h.IP != "" && h.IP != "*" {
			break
		}
		end--
	}
	return hops[:end]
}

// lastAnsweringHop names the furthest hop that replied, which is where the operator's attention
// belongs: "no reply past 10.244.1.1 (hop 2)" is a lead, "the trace failed" is not.
func lastAnsweringHop(hops []model.MTRHop) string {
	for i := len(hops) - 1; i >= 0; i-- {
		if hop := &hops[i]; hop.IP != "" && hop.IP != "*" {
			return fmt.Sprintf("last reply from %s at hop %d", hop.IP, hop.Number)
		}
	}
	return "no hop answered"
}

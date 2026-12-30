// Package trace is the agent's unprivileged MTR engine: mtr's report algorithm (cycles of one probe
// per TTL, per-hop Loss%, Snt, Last, Avg, Best, Wrst, StDev) on an ICMP datagram socket with
// IP_RECVERR, or on a UDP socket where the kernel refuses the ICMP one. Neither needs a capability:
// the routers' Time Exceeded messages reach the socket's error queue, not a raw socket.
//
// The package measures and renders; when to trace and where a report goes belong to the caller.
package trace

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// Config is one trace's shape. The defaults are what Hetzner asks for: mtr -s 1000 -r -c 200.
type Config struct {
	// MaxHops caps the TTL; at most 64, because a probe's sequence is cycle*64 + TTL.
	MaxHops int
	Cycles  int
	// Interval is one cycle; the cycle's probes are spread evenly across it.
	Interval time.Duration
	// Size is the probe's IP packet size, headers included (mtr -s).
	Size int
	// Timeout is how long a probe may stay unanswered before it counts as lost at its hop.
	Timeout time.Duration
	// Mode empty picks ICMP and falls back to UDP when the kernel answers EACCES; model.TraceModeICMP
	// or model.TraceModeUDP forces one.
	Mode string
}

// DefaultConfig is the episode trace of the uplink card: 1000 bytes, 200 cycles at 1s, 2s per probe.
func DefaultConfig() Config {
	return Config{MaxHops: 30, Cycles: 200, Interval: time.Second, Size: 1000, Timeout: 2 * time.Second}
}

func (c *Config) validate() error {
	switch {
	case c.MaxHops < 1 || c.MaxHops > MaxHops:
		return fmt.Errorf("trace: maxHops %d outside 1..%d", c.MaxHops, MaxHops)
	case c.Cycles < 1:
		return fmt.Errorf("trace: cycles %d, want at least 1", c.Cycles)
	case c.Interval <= 0 || c.Timeout <= 0:
		return fmt.Errorf("trace: interval %s and timeout %s must be positive", c.Interval, c.Timeout)
	case c.Size < 0:
		return fmt.Errorf("trace: size %d is negative", c.Size)
	case c.Mode != "" && c.Mode != model.TraceModeICMP && c.Mode != model.TraceModeUDP:
		return fmt.Errorf("trace: mode %q, want icmp, udp or empty", c.Mode)
	}
	return nil
}

// ValidReverseShape bounds work requested by another node. Local configuration
// permits longer intervals, but a remote request must not pin a slot indefinitely.
func ValidReverseShape(cycles, size int, interval time.Duration) bool {
	return cycles >= 1 && cycles <= 1000 && size >= 0 && size <= 65000 &&
		interval > 0 && interval <= time.Hour/time.Duration(cycles)
}

// seqStride is the TTL room in a probe's sequence: sequence = cycle*seqStride + TTL. TTL 0 is never
// sent, so TTLs 1..64 stay distinct from the next cycle's.
const seqStride = 64

// MaxHops is the highest TTL a trace can use.
const MaxHops = seqStride

// pollSlice bounds one wait on the socket so a cancelled context is seen promptly.
const pollSlice = 100 * time.Millisecond

// maxPaths is how many addresses one hop keeps, as mtr's MAX_PATH.
const maxPaths = 16

// Result is one finished (or cut) trace: the measurement part of a model.TraceReport.
type Result struct {
	Destination netip.Addr
	Mode        string
	Size        int
	// Cycles is how many cycles completed.
	Cycles   int
	Interval time.Duration
	Start    time.Time
	End      time.Time
	Reached  bool
	// SendErrors counts probes the kernel refused to send; each is counted as sent and lost.
	SendErrors int
	Hops       []model.TraceHop
}

// Report returns base with the measurement filled in. The caller owns the identity, the source,
// the destination's kind and name, and the trigger.
func (r *Result) Report(base model.TraceReport) model.TraceReport { //nolint:gocritic // a report is a value the caller keeps
	base.Destination.Address = r.Destination.String()
	base.Mode = r.Mode
	base.Size = r.Size
	base.Cycles = r.Cycles
	base.Interval = r.Interval
	base.Start = r.Start.UTC()
	base.End = r.End.UTC()
	base.Reached = r.Reached
	base.Hops = r.Hops
	base.HopsPastNodeSilent = base.NetworkMode == model.TraceNetworkPod && hopsPastNodeSilent(r.Hops, r.Reached)
	return base
}

// hopsPastNodeSilent: the destination answered and no hop between the node (hop 1) and it ever did.
// That is a pod whose packets the CNI does not SNAT toward this destination: the routers answer the
// pod IP and the underlay drops it. Hop 1 itself may be silent too (an eBPF datapath that drops TTL 1
// without an ICMP).
func hopsPastNodeSilent(hops []model.TraceHop, reached bool) bool {
	if !reached || len(hops) < 3 {
		return false
	}
	for _, h := range hops[1 : len(hops)-1] {
		if h.Received > 0 {
			return false
		}
	}
	return true
}

// Tracer runs traces. Safe for concurrent use: every Run opens its own socket.
type Tracer struct {
	open opener
	now  func() time.Time
}

// New returns a tracer on the kernel's sockets.
func New() *Tracer {
	return &Tracer{open: openSocket, now: time.Now}
}

// ErrUnsupported is returned where the platform has no error-queue sockets (anything but Linux).
var ErrUnsupported = errors.New("trace: unprivileged tracing needs Linux (IP_RECVERR)")

// Run traces dst with cfg. A cancelled ctx returns what was measured so far with the context's
// error; probes still in flight at that moment are not counted.
func (t *Tracer) Run(ctx context.Context, dst netip.Addr, cfg Config) (Result, error) { //nolint:gocritic // Config is a value on purpose: Run must not change the caller's
	if err := cfg.validate(); err != nil {
		return Result{}, err
	}
	dst = dst.Unmap()
	if !dst.IsValid() {
		return Result{}, errors.New("trace: no destination address")
	}
	sock, mode, err := openWithFallback(t.open, dst, cfg.Mode, cfg.Size)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = sock.close() }()

	r := &run{
		cfg:   cfg,
		sock:  sock,
		now:   t.now,
		dst:   dst,
		space: sock.idSpace(),
		hops:  make([]hopStats, cfg.MaxHops),
		out:   make(map[int]probe),
	}
	res := Result{Destination: dst, Mode: mode, Size: cfg.Size, Interval: cfg.Interval}
	cycles, runErr := r.loop(ctx)
	res.Cycles = cycles
	res.Start, res.End = r.start, r.now()
	res.Reached = r.reached
	res.SendErrors = r.sendErrs
	res.Hops = r.report()
	if runErr == nil && r.sendErrs > 0 && r.sendErrs == r.xmit {
		runErr = fmt.Errorf("trace: no probe could be sent: %w", r.firstSendErr)
	}
	return res, runErr
}

// opener opens a socket for one trace in the given mode (icmp or udp).
type opener func(dst netip.Addr, mode string, size int) (socket, error)

// openWithFallback opens the ICMP datagram socket and, only where the kernel answers EACCES
// (ping_group_range excludes the GID), the UDP one. A UDP trace is the same Time Exceeded and a Port
// Unreachable at the end, with no sysctl and no capability.
func openWithFallback(open opener, dst netip.Addr, mode string, size int) (socket, string, error) {
	if mode != "" {
		s, err := open(dst, mode, size)
		return s, mode, err
	}
	s, err := open(dst, model.TraceModeICMP, size)
	if err == nil {
		return s, model.TraceModeICMP, nil
	}
	if !errors.Is(err, syscall.EACCES) {
		return nil, "", err
	}
	s, udpErr := open(dst, model.TraceModeUDP, size)
	if udpErr != nil {
		return nil, "", errors.Join(err, udpErr)
	}
	return s, model.TraceModeUDP, nil
}

// socket is one trace's probe socket. ids are 0..idSpace()-1 and must come back in the replies.
type socket interface {
	idSpace() int
	send(id, ttl int) error
	// recv waits until deadline for one reply; ok is false when the deadline passed first.
	recv(deadline time.Time) (rep reply, ok bool, err error)
	close() error
}

type replyKind uint8

const (
	// replyHop is a router's Time Exceeded.
	replyHop replyKind = iota + 1
	// replyDest is the destination: an echo reply, or any ICMP error sent from its address (UDP
	// mode's Port Unreachable).
	replyDest
	// replyUnreach is a router's Destination Unreachable: the path ends at that router.
	replyUnreach
)

type reply struct {
	id   int
	from netip.Addr
	kind replyKind
	at   time.Time
}

type probe struct {
	ttl int
	at  time.Time
}

type run struct {
	cfg   Config
	sock  socket
	now   func() time.Time
	dst   netip.Addr
	space int
	hops  []hopStats
	out   map[int]probe

	start time.Time
	// endTTL is where the path ends (the destination's TTL, or a router's unreachable); 0 = unknown.
	endTTL       int
	reached      bool
	xmit         int
	sendErrs     int
	firstSendErr error
}

// loop runs the cycles and the grace for the last probes; it returns the cycles completed.
func (r *run) loop(ctx context.Context) (int, error) {
	r.start = r.now()
	done := 0
	for cycle := range r.cfg.Cycles {
		cycleStart := r.start.Add(time.Duration(cycle) * r.cfg.Interval)
		limit := r.cfg.MaxHops
		if r.endTTL > 0 {
			limit = r.endTTL
		}
		gap := r.cfg.Interval / time.Duration(limit)
		for ttl := 1; ttl <= limit; ttl++ {
			if err := r.wait(ctx, cycleStart.Add(time.Duration(ttl-1)*gap), false); err != nil {
				r.dropInFlight()
				return done, err
			}
			// The end can be learned in the middle of a cycle, while waiting for this TTL's slot:
			// TTLs past it would only be answered by the destination again.
			if r.endTTL > 0 && ttl > r.endTTL {
				break
			}
			if len(r.out) == r.space {
				r.dropInFlight()
				return done, errors.New("trace: all probe IDs in flight")
			}
			r.send(cycle, ttl)
		}
		done = cycle + 1
	}
	// Grace for the last cycle: its probes have their full timeout, as every earlier probe had.
	err := r.wait(ctx, r.now().Add(r.cfg.Timeout), true)
	r.dropInFlight()
	return done, err
}

func (r *run) send(cycle, ttl int) {
	id := (cycle*seqStride + ttl) % r.space
	// A fast UDP trace can wrap while earlier probes are still in flight.
	// Keep the normal cycle/TTL encoding whenever its ID is available.
	for {
		if _, busy := r.out[id]; !busy {
			break
		}
		id = (id + 1) % r.space
	}
	at := r.now()
	h := &r.hops[ttl-1]
	h.xmit++
	r.xmit++
	if err := r.sock.send(id, ttl); err != nil {
		// Counted as sent and lost: a send refused during an outage (no route) is the outage.
		r.sendErrs++
		if r.firstSendErr == nil {
			r.firstSendErr = err
		}
		return
	}
	h.transit++
	r.out[id] = probe{ttl: ttl, at: at}
}

// wait reads replies until deadline (or, idle, until nothing is in flight).
func (r *run) wait(ctx context.Context, deadline time.Time, idle bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.expire()
		now := r.now()
		if !now.Before(deadline) || (idle && len(r.out) == 0) {
			return nil
		}
		until := deadline
		if slice := now.Add(pollSlice); slice.Before(until) {
			until = slice
		}
		rep, ok, err := r.sock.recv(until)
		if err != nil {
			return fmt.Errorf("trace: receive: %w", err)
		}
		if ok {
			r.handle(rep)
		}
	}
}

// expire drops probes unanswered for longer than the timeout: they are lost at their hop.
func (r *run) expire() {
	now := r.now()
	for id, p := range r.out {
		if now.Sub(p.at) > r.cfg.Timeout {
			r.hops[p.ttl-1].transit--
			delete(r.out, id)
		}
	}
}

// dropInFlight un-sends what is still in flight when the run stops: mtr leaves those probes out of
// Loss%, and leaving them out of Snt too keeps Loss% = lost/Snt for every reader of the report.
func (r *run) dropInFlight() {
	for id, p := range r.out {
		h := &r.hops[p.ttl-1]
		h.transit--
		h.xmit--
		delete(r.out, id)
	}
}

func (r *run) handle(rep reply) {
	p, ok := r.out[rep.id]
	if !ok {
		return // late past its timeout, or for a probe this run never sent
	}
	delete(r.out, rep.id)
	h := &r.hops[p.ttl-1]
	h.transit--
	rtt := rep.at.Sub(p.at)
	if rtt > r.cfg.Timeout {
		return
	}
	h.record(rep.from, rtt)
	dest := rep.kind == replyDest || rep.from == r.dst
	if dest {
		r.reached = true
	}
	if (dest || rep.kind == replyUnreach) && (r.endTTL == 0 || p.ttl < r.endTTL) {
		r.endTTL = p.ttl
	}
}

// report lists the hops mtr's report would: through the end of the path when it is known, else
// through one past the last hop that answered (mtr's net_max).
func (r *run) report() []model.TraceHop {
	n := r.endTTL
	if n == 0 {
		for i := range r.hops {
			if len(r.hops[i].addrs) > 0 {
				n = i + 2
			}
		}
		n = min(n, len(r.hops))
	}
	out := make([]model.TraceHop, 0, n)
	for i := range n {
		out = append(out, r.hops[i].traceHop(i+1))
	}
	return out
}

package uplink

import (
	"context"
	"errors"
	"net/netip"
	"time"
)

// lateFactor bounds how far a burst may slip: a send slot, or the end of the reply wait, observed more
// than lateFactor x packetGap after its time means the agent could not run, and the burst is dropped.
const lateFactor = 5

// pingConn is one burst's ICMP echo socket toward one destination.
type pingConn interface {
	// send sends the echo with sequence seq.
	send(seq int) error
	// recv waits until deadline for one echo reply from the destination; ok is false when the
	// deadline passed first.
	recv(deadline time.Time) (seq int, ok bool, err error)
	close() error
}

// pingOpener opens a fresh echo socket toward dst: a new socket per burst is a new echo id, so a new
// flow hash across an ECMP or LAG member set (30.11: one flow crossed a clean member while TCP flows
// hit the lossy one).
type pingOpener func(dst netip.Addr) (pingConn, error)

// clock is the burst's time: real in the agent, fake in the tests.
type clock interface {
	now() time.Time
	// sleepUntil waits until t or until ctx ends.
	sleepUntil(ctx context.Context, t time.Time) error
}

type realClock struct{}

func (realClock) now() time.Time { return time.Now() }

func (realClock) sleepUntil(ctx context.Context, t time.Time) error {
	d := time.Until(t)
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type burstShape struct {
	packets int
	gap     time.Duration
	timeout time.Duration
}

type burstResult struct {
	sent, received int
	// late: a send slot or the end of the wait slipped by more than lateFactor x gap. The counts
	// are then not a measurement of the network and nothing of the burst is counted.
	late bool
}

// errBurstCancelled marks a burst cut by the context: no result, as a cancelled probe has none.
var errBurstCancelled = errors.New("uplink: burst cancelled")

/*
runBurst sends shape.packets echoes shape.gap apart on a fresh socket and waits for the replies until
shape.timeout after the last send slot, the 3.0 UDP burst shape. A reply after that deadline is lost,
a duplicate counts once. A send the kernel refuses counts as sent and lost: during an outage that
refusal (no route) is the outage.
*/
func runBurst(ctx context.Context, open pingOpener, clk clock, dst netip.Addr, shape burstShape) (burstResult, error) {
	conn, err := open(dst)
	if err != nil {
		return burstResult{}, err
	}
	defer func() { _ = conn.close() }()

	slip := time.Duration(lateFactor) * shape.gap
	var res burstResult
	start := clk.now()
	for i := range shape.packets {
		slot := start.Add(time.Duration(i) * shape.gap)
		if err := clk.sleepUntil(ctx, slot); err != nil {
			return burstResult{}, errBurstCancelled
		}
		if clk.now().Sub(slot) > slip {
			res.late = true
		}
		res.sent++
		_ = conn.send(i)
	}
	deadline := start.Add(time.Duration(shape.packets-1)*shape.gap + shape.timeout)
	seen := make([]bool, shape.packets)
	for {
		if ctx.Err() != nil {
			return burstResult{}, errBurstCancelled
		}
		seq, ok, err := conn.recv(deadline)
		if err != nil {
			// A broken socket hears nothing more: what was heard stands, the rest is lost.
			break
		}
		if !ok {
			break
		}
		if seq >= 0 && seq < len(seen) && !seen[seq] && !clk.now().After(deadline) {
			seen[seq] = true
			res.received++
		}
	}
	if clk.now().Sub(deadline) > slip {
		res.late = true
	}
	return res, nil
}

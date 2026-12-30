package uplink

import (
	"context"
	"net/netip"
	"sync"
	"time"
)

var t0 = time.Date(2026, 11, 30, 11, 10, 0, 0, time.UTC)

// fakeClock moves only when the burst sleeps or waits. sendLag adds a slip to the send at that index
// (scheduler starvation); readLag is how late a wait that hears nothing notices its deadline.
type fakeClock struct {
	mu      sync.Mutex
	t       time.Time
	sendLag map[int]time.Duration
	sends   int
	readLag time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{t: t0} }

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) sleepUntil(ctx context.Context, t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.t) {
		c.t = t
	}
	c.t = c.t.Add(c.sendLag[c.sends])
	c.sends++
	return ctx.Err()
}

func (c *fakeClock) advanceTo(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.t) {
		c.t = t
	}
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakePath answers echoes: rtt per sequence (absent: lost), extra duplicates, send errors.
type fakePath struct {
	clk      *fakeClock
	rtt      func(seq int) (time.Duration, bool)
	dup      map[int]bool
	sendErr  map[int]error
	openErr  error
	opened   int
	openedTo []netip.Addr
	mu       sync.Mutex
}

func (p *fakePath) open(dst netip.Addr) (pingConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened++
	p.openedTo = append(p.openedTo, dst)
	if p.openErr != nil {
		return nil, p.openErr
	}
	return &fakeConn{path: p}, nil
}

type arrival struct {
	seq int
	at  time.Time
}

type fakeConn struct {
	path    *fakePath
	pending []arrival
}

func (c *fakeConn) send(seq int) error {
	if err := c.path.sendErr[seq]; err != nil {
		return err
	}
	rtt, ok := c.path.rtt(seq)
	if !ok {
		return nil
	}
	at := c.path.clk.now().Add(rtt)
	c.pending = append(c.pending, arrival{seq: seq, at: at})
	if c.path.dup[seq] {
		c.pending = append(c.pending, arrival{seq: seq, at: at.Add(time.Millisecond)})
	}
	return nil
}

func (c *fakeConn) recv(deadline time.Time) (int, bool, error) {
	best := -1
	for i, a := range c.pending {
		if !a.at.After(deadline) && (best < 0 || a.at.Before(c.pending[best].at)) {
			best = i
		}
	}
	if best < 0 {
		c.path.clk.advanceTo(deadline)
		c.path.clk.add(c.path.clk.readLag)
		return 0, false, nil
	}
	a := c.pending[best]
	c.pending = append(c.pending[:best], c.pending[best+1:]...)
	c.path.clk.advanceTo(a.at)
	return a.seq, true, nil
}

func (c *fakeConn) close() error { return nil }

func allAnswer(rtt time.Duration) func(int) (time.Duration, bool) {
	return func(int) (time.Duration, bool) { return rtt, true }
}

func lose(lost ...int) func(int) (time.Duration, bool) {
	set := map[int]bool{}
	for _, l := range lost {
		set[l] = true
	}
	return func(seq int) (time.Duration, bool) { return 10 * time.Millisecond, !set[seq] }
}

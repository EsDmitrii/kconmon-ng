package uplink

import (
	"context"
	"net/netip"
	"sort"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// viaForget drops an external target nothing has probed for this long: it left the assignment.
const viaForget = 30 * time.Minute

/*
viaEntry is one external target's path. An egress outage pages the fleet form of NodeUplinkDegraded,
which explains ExternalTargetDown only for targets behind the gateway: a target inside the cluster's
networks that dies during the outage must still page. The path is found the way the gateway is: the
route lookup under hostNetwork, the walk in the pod network, and its first router past the node is
compared with the gateway.
*/
type viaEntry struct {
	addr    netip.Addr
	seen    time.Time
	via     string
	checked time.Time
	gateway netip.Addr
	// tried: the last attempt; one that learned nothing is retried after retryEvery, not every round.
	tried time.Time
}

// ObserveExternal records the address an external target's probe went to; the next rounds work out
// its path. Called for every external result, so it only stores.
func (c *Checker) ObserveExternal(target string, addr netip.Addr) {
	if target == "" || !addr.IsValid() {
		return
	}
	addr = addr.Unmap()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.via == nil {
		c.via = make(map[string]*viaEntry)
	}
	e, ok := c.via[target]
	if !ok || e.addr != addr {
		e = &viaEntry{addr: addr}
		c.via[target] = e
	}
	e.seen = c.clk.now()
}

/*
classifyVia works out the paths that are due: new targets, a changed gateway, or a result older than a
rediscovery period. A route lookup is cheap; a walk takes about two seconds, so a round does at most
one, and a fleet of new targets is classified over a few rounds. Nothing is known while the gateway is
undiscovered or discovery is off: those targets carry no via series.
*/
func (c *Checker) classifyVia(ctx context.Context) []model.UplinkVia {
	now := c.clk.now()
	c.mu.Lock()
	gw := c.gw.current
	var due []string
	for name, e := range c.via {
		if now.Sub(e.seen) > viaForget {
			delete(c.via, name)
			continue
		}
		stale := e.via == "" || e.gateway != gw || now.Sub(e.checked) >= rediscoverEvery
		if stale && now.Sub(e.tried) >= retryEvery {
			due = append(due, name)
		}
	}
	c.mu.Unlock()
	sort.Strings(due)

	if gw.IsValid() && c.mode != DiscoveryOff {
		walked := false
		for _, name := range due {
			c.mu.Lock()
			e, ok := c.via[name]
			var addr netip.Addr
			if ok {
				addr = e.addr
			}
			c.mu.Unlock()
			if !ok || (c.mode == DiscoveryTrace && walked) {
				continue
			}
			walked = walked || c.mode == DiscoveryTrace
			via, known := c.pathOf(ctx, addr, gw)
			c.mu.Lock()
			if e, ok := c.via[name]; ok && e.addr == addr {
				e.tried = c.clk.now()
				if known {
					e.via, e.checked, e.gateway = via, e.tried, gw
				}
			}
			c.mu.Unlock()
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]model.UplinkVia, 0, len(c.via))
	for name, e := range c.via {
		if e.via != "" && e.gateway == gw && gw.IsValid() {
			out = append(out, model.UplinkVia{Target: name, Via: e.via})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out
}

// pathOf is gateway when the first router toward addr is the uplink gateway gw, else local; known is
// false when the lookup or the walk said nothing.
func (c *Checker) pathOf(ctx context.Context, addr, gw netip.Addr) (via string, known bool) {
	var first netip.Addr
	if c.mode == DiscoveryRoute {
		hop, err := c.route(addr)
		if err != nil {
			return "", false
		}
		first = hop
	} else {
		podGateway, _ := c.route(addr)
		hops, err := c.walk(ctx, addr)
		if err != nil {
			return "", false
		}
		hop, ok := pickGateway(hops, c.selfOf(podGateway))
		if !ok {
			return "", false
		}
		first = hop
	}
	if first == gw {
		return model.UplinkViaGateway, true
	}
	return model.UplinkViaLocal, true
}

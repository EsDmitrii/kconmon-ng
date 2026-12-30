package trace

import (
	"math"
	"net/netip"
	"slices"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// hopStats is mtr's per-hop state (net.c, struct nethost) with its integer microsecond arithmetic,
// so a report reads the same numbers mtr would print for the same replies.
type hopStats struct {
	xmit     int
	returned int
	transit  int
	last     int // microseconds
	best     int
	worst    int
	avg      int
	ssd      int64
	// addrs are the addresses that answered at this TTL, first seen first.
	addrs []netip.Addr
}

func (h *hopStats) record(from netip.Addr, rtt time.Duration) {
	us := int(rtt.Microseconds())
	h.last = us
	if h.returned < 1 {
		h.best, h.worst = us, us
		h.avg, h.ssd = 0, 0
	}
	h.best = min(h.best, us)
	h.worst = max(h.worst, us)
	h.returned++
	// net_process_ping: avg is an int updated by a double, ssd a long long updated by a double;
	// each assignment truncates toward zero as C's conversion does.
	oldAvg := h.avg
	h.avg = int(float64(h.avg) + float64(us-oldAvg)/float64(h.returned))
	h.ssd = int64(float64(h.ssd) + float64(us-oldAvg)*float64(us-h.avg))
	if from.IsValid() && len(h.addrs) < maxPaths && !slices.Contains(h.addrs, from) {
		h.addrs = append(h.addrs, from)
	}
}

// stdev is mtr's net_stdev, truncated to whole microseconds.
func (h *hopStats) stdev() int {
	if h.returned > 1 {
		return int(math.Sqrt(float64(h.ssd) / (float64(h.returned) - 1.0)))
	}
	return 0
}

func (h *hopStats) traceHop(number int) model.TraceHop {
	hop := model.TraceHop{
		Number:   number,
		Sent:     h.xmit,
		Received: h.returned,
		Last:     usec(h.last),
		Avg:      usec(h.avg),
		Best:     usec(h.best),
		Worst:    usec(h.worst),
		StDev:    usec(h.stdev()),
	}
	if h.xmit > 0 {
		hop.LossRatio = float64(h.xmit-h.returned) / float64(h.xmit)
	}
	if len(h.addrs) > 0 {
		hop.Address = h.addrs[0].String()
		for _, a := range h.addrs[1:] {
			hop.Others = append(hop.Others, a.String())
		}
	}
	return hop
}

func usec(v int) time.Duration { return time.Duration(v) * time.Microsecond }

// lossMilliPercent is mtr's net_loss: Loss% times 1000, truncated, over the probes sent.
func lossMilliPercent(sent, received int) int {
	if sent == 0 {
		return 0
	}
	return int(1000 * (100 - (100.0 * float64(received) / float64(sent))))
}

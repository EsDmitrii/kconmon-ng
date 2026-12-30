//go:build linux && tracenetns

package trace

import (
	"bufio"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// TestNetns is the real-kernel half of the engine's tests (uplink card K1). testdata/netns/run.sh
// builds a -> r1 -> r2 -> b in network namespaces with netem loss on r1 -> r2 and runs this test in
// a as an unprivileged user, once per case, describing the case in the environment:
//
//	TRACE_DST        destination address
//	TRACE_HOPS       the addresses the report must list, comma-separated
//	TRACE_LOSSY      the hop numbers behind the lossy link
//	TRACE_LOSS       the link's loss in percent
//	TRACE_WANT_MODE  icmp or udp: the socket the engine must have ended up on
//	TRACE_MODE       force a mode (empty: ICMP, UDP on EACCES)
//	TRACE_CYCLES, TRACE_INTERVAL
func TestNetns(t *testing.T) {
	dst := os.Getenv("TRACE_DST")
	if dst == "" {
		t.Skip("run by testdata/netns/run.sh inside its namespaces")
	}
	if capEff := procStatus(t, "CapEff"); strings.Trim(capEff, "0") != "" {
		t.Fatalf("CapEff %s: the trace must run with no capabilities", capEff)
	}
	cfg := DefaultConfig()
	cfg.MaxHops = 8
	cfg.Cycles = envInt(t, "TRACE_CYCLES", 200)
	cfg.Mode = os.Getenv("TRACE_MODE")
	if iv := os.Getenv("TRACE_INTERVAL"); iv != "" {
		d, err := time.ParseDuration(iv)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Interval = d
	}

	res, err := New().Run(t.Context(), netip.MustParseAddr(dst), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	rep := res.Report(model.TraceReport{SourceNode: "a", NetworkMode: model.TraceNetworkHost,
		Trigger: model.TraceTrigger{Kind: "on-demand", At: res.Start}})
	t.Logf("uid %d gid %d\n%s", os.Getuid(), os.Getgid(), Text(&rep))

	if want := os.Getenv("TRACE_WANT_MODE"); res.Mode != want {
		t.Errorf("mode %s, want %s", res.Mode, want)
	}
	if !res.Reached || res.Cycles != cfg.Cycles {
		t.Errorf("reached %v after %d cycles, want the destination over all %d", res.Reached, res.Cycles, cfg.Cycles)
	}
	wantHops := strings.Split(os.Getenv("TRACE_HOPS"), ",")
	if len(res.Hops) != len(wantHops) {
		t.Fatalf("%d hops, want %v", len(res.Hops), wantHops)
	}
	loss := float64(envInt(t, "TRACE_LOSS", 10)) / 100
	lossy := map[int]bool{}
	for f := range strings.SplitSeq(os.Getenv("TRACE_LOSSY"), ",") {
		if n, err := strconv.Atoi(f); err == nil {
			lossy[n] = true
		}
	}
	for i, h := range res.Hops {
		if h.Address != wantHops[i] || h.Sent != cfg.Cycles {
			t.Errorf("hop %d: %s sent %d, want %s sent %d", h.Number, h.Address, h.Sent, wantHops[i], cfg.Cycles)
		}
		if slices.Contains(h.Others, wantHops[i]) {
			t.Errorf("hop %d lists its own address among the others: %v", h.Number, h.Others)
		}
		if lossy[h.Number] {
			if h.LossRatio < loss-0.05 || h.LossRatio > loss+0.05 {
				t.Errorf("hop %d loss %.1f%%, want %.0f%% +- 5", h.Number, h.LossRatio*100, loss*100)
			}
		} else if h.LossRatio > 0.02 {
			t.Errorf("hop %d loss %.1f%% before the lossy link, want about 0", h.Number, h.LossRatio*100)
		}
		if h.Received > 0 && (h.Best > h.Avg || h.Avg > h.Worst) {
			t.Errorf("hop %d best %s avg %s worst %s out of order", h.Number, h.Best, h.Avg, h.Worst)
		}
	}
}

func envInt(t *testing.T, key string, def int) int {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		t.Fatalf("%s=%q: %v", key, v, err)
	}
	return n
}

func procStatus(t *testing.T, field string) string {
	t.Helper()
	f, err := os.Open("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), field+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	t.Fatalf("no %s in /proc/self/status", field)
	return ""
}

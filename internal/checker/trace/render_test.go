package trace

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

var updateTraceGolden = flag.Bool("update-trace-golden", false, "rewrite internal/checker/trace/testdata/*.txt")

func ms10(tenths ...int) []time.Duration {
	out := make([]time.Duration, len(tenths))
	for i, t := range tenths {
		out[i] = time.Duration(t) * 100 * time.Microsecond
	}
	return out
}

// hop builds a hop from Loss%-style counts and RTTs in tenths of a millisecond (last avg best wrst sd).
func hop(n int, address string, sent, received int, tenths ...int) model.TraceHop {
	h := model.TraceHop{Number: n, Address: address, Sent: sent, Received: received}
	if len(tenths) == 5 {
		d := ms10(tenths...)
		h.Last, h.Avg, h.Best, h.Worst, h.StDev = d[0], d[1], d[2], d[3], d[4]
	}
	return h
}

// captureReport has the numbers and the address lengths of an mtr -r -c 60 taken during the
// 30.11 uplink episode, addresses swapped for documentation ones of the same length: the hop lines
// of this golden are byte for byte what mtr 0.9x printed for that capture.
func captureReport() model.TraceReport {
	return model.TraceReport{
		AgentVersion: "3.0.0",
		SourceNode:   "worker-node1",
		NetworkMode:  model.TraceNetworkHost,
		Destination:  model.TraceDestination{Kind: "anchor", Name: "cloudflare", Address: "1.1.1.1"},
		Mode:         model.TraceModeICMP,
		Size:         1000,
		Cycles:       60,
		Interval:     time.Second,
		Start:        time.Date(2026, 11, 30, 11, 11, 42, 0, time.UTC),
		Trigger: model.TraceTrigger{Kind: "gateway", LossRatio: 0.06, Window: 60 * time.Second,
			At: time.Date(2026, 11, 30, 11, 10, 51, 0, time.UTC)},
		Reached: true,
		Hops: []model.TraceHop{
			hop(1, "198.51.100.127", 60, 59, 92, 105, 2, 439, 109),
			hop(2, "198.51.100.210", 60, 54, 3, 15, 3, 357, 50),
			hop(3, "100.127.224.110", 60, 51, 51, 52, 51, 71, 3),
			hop(4, "100.127.224.217", 60, 55, 53, 54, 53, 59, 1),
			hop(5, "198.51.100.134", 60, 54, 634, 101, 53, 634, 96),
			hop(6, "203.0.113.179", 60, 55, 55, 54, 53, 61, 1),
			hop(7, "203.0.113.123", 60, 57, 198, 142, 55, 448, 86),
			hop(8, "1.1.1.1", 60, 58, 57, 59, 55, 92, 6),
		},
	}
}

func silentECMPUDPReport() model.TraceReport {
	return model.TraceReport{
		SourceNode:  "n5",
		NetworkMode: model.TraceNetworkPod,
		Destination: model.TraceDestination{Kind: "peer", Name: "n9", Address: "10.0.9.9"},
		Mode:        model.TraceModeUDP,
		Size:        1000,
		Cycles:      10,
		Interval:    500 * time.Millisecond,
		Start:       time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC),
		Trigger: model.TraceTrigger{Kind: "peer", Target: "n9", Detail: "TCP 2 of 12 failed",
			At: time.Date(2026, 12, 11, 8, 59, 30, 0, time.UTC)},
		Hops: []model.TraceHop{
			hop(1, "10.0.5.5", 10, 10, 1, 1, 1, 2, 0),
			{Number: 2, Sent: 10},
			func() model.TraceHop {
				h := hop(3, "10.0.200.1", 10, 7, 12, 11, 9, 14, 2)
				h.Others = []string{"10.0.200.2", "10.0.200.3"}
				return h
			}(),
			{Number: 4, Sent: 10},
		},
	}
}

func wideV6Report() model.TraceReport {
	return model.TraceReport{
		AgentVersion: "3.0.0",
		SourceNode:   "n1",
		NetworkMode:  model.TraceNetworkHost,
		Mode:         model.TraceModeICMP,
		Size:         1000,
		Cycles:       200,
		Interval:     time.Second,
		Start:        time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC),
		Trigger:      model.TraceTrigger{Kind: "on-demand", At: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)},
		Reached:      true,
		Hops: []model.TraceHop{
			hop(1, "fe80::1", 200, 200, 3, 4, 2, 9, 1),
			hop(2, "2001:db8:ffff:1234:5678:9abc:def0:1", 200, 180, 52, 55, 50, 120, 7),
			hop(3, "2001:db8::2", 200, 180, 61, 60, 58, 99, 4),
		},
	}
}

func podSilentReport() model.TraceReport {
	res := Result{
		Destination: addr("10.0.9.9"), Mode: model.TraceModeICMP, Size: 1000, Cycles: 200,
		Interval: time.Second, Start: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC), Reached: true,
		Hops: []model.TraceHop{
			hop(1, "10.0.5.5", 200, 200, 1, 1, 1, 3, 0),
			{Number: 2, Sent: 200},
			{Number: 3, Sent: 200},
			hop(4, "10.0.9.9", 200, 200, 5, 5, 4, 9, 1),
		},
	}
	return res.Report(model.TraceReport{
		AgentVersion: "3.0.0", SourceNode: "n5", NetworkMode: model.TraceNetworkPod,
		Destination: model.TraceDestination{Kind: "peer", Name: "n9"},
		Trigger: model.TraceTrigger{Kind: "break", Detail: "across every peer",
			At: time.Date(2026, 12, 11, 8, 59, 0, 0, time.UTC)},
	})
}

func TestTextGoldens(t *testing.T) {
	cases := map[string]model.TraceReport{
		"capture.txt":         captureReport(),
		"silent-ecmp-udp.txt": silentECMPUDPReport(),
		"wide-v6.txt":         wideV6Report(),
		"pod-hops-silent.txt": podSilentReport(),
	}
	for name, rep := range cases {
		t.Run(name, func(t *testing.T) {
			got := Text(&rep)
			path := filepath.Join("testdata", name)
			if *updateTraceGolden {
				if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update-trace-golden to create it)", err)
			}
			if got != string(want) {
				t.Errorf("Text() differs from %s:\n got:\n%s\nwant:\n%s", path, got, want)
			}
		})
	}
}

// The capture's lines, as mtr printed them: the layout and the numbers must not drift from that.
func TestTextMatchesMtrLayout(t *testing.T) {
	rep := captureReport()
	lines := strings.Split(Text(&rep), "\n")
	want := []string{
		"kconmon-ng 3.0.0 trace: ICMP echo, 1000 bytes, 60 cycles at 1s, host network",
		"Trigger: gateway loss 6.0% over 60s at 2026-11-30T11:10:51Z",
		"Start: 2026-11-30T11:11:42+0000",
		"HOST: worker-node1                Loss%   Snt   Last   Avg  Best  Wrst StDev",
		"  1.|-- 198.51.100.127             1.7%    60    9.2  10.5   0.2  43.9  10.9",
		"  2.|-- 198.51.100.210            10.0%    60    0.3   1.5   0.3  35.7   5.0",
		"  3.|-- 100.127.224.110           15.0%    60    5.1   5.2   5.1   7.1   0.3",
	}
	for i, w := range want {
		if lines[i] != w {
			t.Errorf("line %d\n got %q\nwant %q", i+1, lines[i], w)
		}
	}
}

func TestTextSilentHopIsMtrs100Point0(t *testing.T) {
	rep := silentECMPUDPReport()
	text := Text(&rep)
	// Seven characters in mtr's six-wide Loss% field: Snt overwrites the '%'.
	if want := "  2.|-- ???                       100.0    10    0.0   0.0   0.0   0.0   0.0\n"; !strings.Contains(text, want) {
		t.Errorf("no silent hop line %q in\n%s", want, text)
	}
	if want := "        10.0.200.2                       \n"; !strings.Contains(text, want) {
		t.Errorf("no ECMP line %q in\n%s", want, text)
	}
}

func TestTextHeaderVariants(t *testing.T) {
	at := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		rep  model.TraceReport
		want string
	}{
		{"udp on the pod network, no version", model.TraceReport{Mode: "udp", NetworkMode: "pod", Size: 64, Cycles: 10,
			Interval: 50 * time.Millisecond}, "kconmon-ng trace: UDP datagrams, 64 bytes, 10 cycles at 0.05s, pod network"},
		{"no trigger", model.TraceReport{Mode: "icmp", NetworkMode: "host", Size: 1000, Cycles: 1, Interval: time.Second},
			"Trigger: none"},
		{"anchor loss", model.TraceReport{Trigger: model.TraceTrigger{Kind: "anchor", Target: "hetzner",
			LossRatio: 0.0375, Window: 90 * time.Second, At: at}}, "Trigger: anchor hetzner loss 3.8% over 90s at 2026-12-11T08:00:00Z"},
		{"on demand", model.TraceReport{Trigger: model.TraceTrigger{Kind: "on-demand", At: at.In(time.FixedZone("x", 3600))}},
			"Trigger: on demand at 2026-12-11T08:00:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if text := Text(&tc.rep); !strings.Contains(text, tc.want+"\n") {
				t.Errorf("no line %q in\n%s", tc.want, text)
			}
		})
	}
}

func TestTextWideOnlyWhenANameDoesNotFit(t *testing.T) {
	short := mtrReport("n1", []model.TraceHop{hop(1, "1234:5678:9abc:def0::1", 1, 1, 1, 1, 1, 1, 0)}) // 22 chars
	long := mtrReport("n1", []model.TraceHop{hop(1, "1234:5678:9abc:def0:1:2:3:4", 1, 1, 1, 1, 1, 1, 0)})
	if !strings.HasPrefix(short[0], "HOST: n1                          Loss%") {
		t.Errorf("a 22-character address switched to the wide layout: %q", short[0])
	}
	if !strings.Contains(long[1], "1234:5678:9abc:def0:1:2:3:4  0.0%") {
		t.Errorf("a 27-character address was cut: %q", long[1])
	}
	nameHost := mtrReport(strings.Repeat("h", 28), nil)
	if !strings.HasPrefix(nameHost[0], "HOST: "+strings.Repeat("h", 28)+" Loss%") {
		t.Errorf("a 28-character host was cut: %q", nameHost[0])
	}
}

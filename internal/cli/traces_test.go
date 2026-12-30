package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func tracesFixture() []model.TraceReport {
	start := time.Date(2026, 11, 30, 11, 11, 42, 0, time.UTC)
	return []model.TraceReport{
		{
			ID: "0f3c1d2e", AgentVersion: "3.0.0", SourceNode: "adm-kuber-10", NetworkMode: model.TraceNetworkHost,
			Destination: model.TraceDestination{Kind: "anchor", Name: "cloudflare", Address: "1.1.1.1"},
			Mode:        model.TraceModeICMP, Size: 1000, Cycles: 200, Interval: time.Second, Start: start,
			End: start.Add(200 * time.Second), Reached: true,
			Trigger: model.TraceTrigger{Kind: "gateway", LossRatio: 0.06, Window: time.Minute, At: start.Add(-51 * time.Second)},
			Hops: []model.TraceHop{
				{Number: 1, Address: "213.133.96.127", Sent: 200, Received: 197, LossRatio: 0.015,
					Last: 9200 * time.Microsecond, Avg: 10500 * time.Microsecond, Best: 200 * time.Microsecond,
					Worst: 43900 * time.Microsecond, StDev: 10900 * time.Microsecond},
				{Number: 2, Address: "1.1.1.1", Sent: 200, Received: 188, LossRatio: 0.06,
					Last: 12 * time.Millisecond, Avg: 12 * time.Millisecond, Best: 11 * time.Millisecond,
					Worst: 14 * time.Millisecond, StDev: time.Millisecond},
			},
		},
		{
			ID: "7a9b", SourceNode: "adm-kuber-08", NetworkMode: model.TraceNetworkPod,
			Destination: model.TraceDestination{Kind: "peer", Name: "adm-kuber-10", Address: "192.0.2.10"},
			Mode:        model.TraceModeUDP, Size: 1000, Cycles: 200, Interval: time.Second, Start: start.Add(time.Minute),
			End: start.Add(260 * time.Second), Reached: false,
			Trigger: model.TraceTrigger{Kind: "reverse", Detail: "of 0f3c1d2e", At: start.Add(time.Minute)},
			Hops:    []model.TraceHop{{Number: 1, Sent: 200, LossRatio: 1}},
		},
	}
}

func tracesHandler(t *testing.T, gotQuery *string) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/traces", func(w http.ResponseWriter, r *http.Request) {
		*gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TraceList{Traces: tracesFixture()})
	})
	return mux
}

const tracesTableGolden = `STARTED                SOURCE         DESTINATION                      MODE        TRIGGER               LOSS        ID
2026-11-30T11:11:42Z   adm-kuber-10   anchor cloudflare (1.1.1.1)      icmp/host   gateway 6%            6%          0f3c1d2e
2026-11-30T11:12:42Z   adm-kuber-08   peer adm-kuber-10 (192.0.2.10)   udp/pod     reverse of 0f3c1d2e   unreached   7a9b
`

func TestTracesCommandTable(t *testing.T) {
	var q string
	out, _, code := runCLI(t, tracesHandler(t, &q), "traces", "--node", "adm-kuber-10")
	if code != exitOK {
		t.Fatalf("exit=%d", code)
	}
	if out != tracesTableGolden {
		t.Errorf("traces table:\n%s\nwant:\n%s", out, tracesTableGolden)
	}
	if q != "node=adm-kuber-10" {
		t.Errorf("query %q, want node only", q)
	}
}

// --text prints each trace as mtr's report under its header, the way it goes to a provider.
func TestTracesCommandText(t *testing.T) {
	var q string
	out, _, code := runCLI(t, tracesHandler(t, &q), "traces", "--since", "2h", "--text")
	if code != exitOK {
		t.Fatalf("exit=%d", code)
	}
	want := `# 0f3c1d2e
kconmon-ng 3.0.0 trace: ICMP echo, 1000 bytes, 200 cycles at 1s, host network
Trigger: gateway loss 6.0% over 60s at 2026-11-30T11:10:51Z
Start: 2026-11-30T11:11:42+0000
HOST: adm-kuber-10                Loss%   Snt   Last   Avg  Best  Wrst StDev
  1.|-- 213.133.96.127             1.5%   200    9.2  10.5   0.2  43.9  10.9
  2.|-- 1.1.1.1                    6.0%   200   12.0  12.0  11.0  14.0   1.0
`
	if !strings.HasPrefix(out, want) {
		t.Errorf("text:\n%s\nwant it to start with:\n%s", out, want)
	}
	if !strings.Contains(out, "\n\n# 7a9b\n") || !strings.Contains(out, "Trigger: reverse of 0f3c1d2e at 2026-11-30T11:12:42Z") {
		t.Errorf("second trace missing or not separated:\n%s", out)
	}
	if !strings.HasPrefix(q, "since=") {
		t.Errorf("query %q, want since", q)
	}
}

func TestTracesCommandJSONAndEmpty(t *testing.T) {
	var q string
	out, _, code := runCLI(t, tracesHandler(t, &q), "traces", "-o", "json")
	if code != exitOK || !strings.Contains(out, `"id": "0f3c1d2e"`) {
		t.Fatalf("json exit=%d:\n%s", code, out)
	}
	var b strings.Builder
	if err := formatTraces(&b, nil); err != nil || b.String() != "No traces.\n" {
		t.Errorf("empty list: %q", b.String())
	}
}

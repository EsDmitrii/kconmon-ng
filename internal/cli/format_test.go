package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestHumanizeDuration(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want string
	}{
		{0, "0s"},
		{-5, "0s"},
		{500 * time.Nanosecond, "500ns"},
		{1500 * time.Nanosecond, "1.5µs"},
		{2 * time.Millisecond, "2ms"},
		{1500 * time.Microsecond, "1.5ms"},
		{1200 * time.Millisecond, "1.2s"},
		{3 * time.Second, "3s"},
	}
	for _, c := range cases {
		if got := humanizeDuration(c.in); got != c.want {
			t.Errorf("humanizeDuration(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHumanizePct(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0, "0%"},
		{0.5, "50%"},
		{1, "100%"},
		{0.125, "12.5%"},
		{-1, "-"},
	}
	for _, c := range cases {
		if got := humanizePct(c.in); got != c.want {
			t.Errorf("humanizePct(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// sampleTopology is three Kubernetes nodes (one without an agent) plus one external host that
// registered through the gateway: it has an agent row but no Node, and carries the external label.
func sampleTopology() *model.TopologySnapshot {
	now := time.Now()
	return &model.TopologySnapshot{
		Nodes: []model.NodeInfo{
			{Name: "node-1", Zone: "us-east-1a", Ready: true},
			{Name: "node-2", Zone: "us-east-1b", Ready: true},
			{Name: "node-3", Zone: "us-east-1c", Ready: false},
		},
		Agents: []model.AgentInfo{
			{ID: "node-1-kconmon-ng-agent-aaaaa", NodeName: "node-1", PodIP: "10.0.0.1", Zone: "us-east-1a", LastSeen: now.Add(-5 * time.Second)},
			{ID: "node-2-kconmon-ng-agent-bbbbb", NodeName: "node-2", PodIP: "10.0.0.2", Zone: "us-east-1b", LastSeen: now.Add(-2 * time.Second)},
			{ID: "edge-01-agent", NodeName: "edge-01", PodIP: "192.0.2.10", Zone: "office", LastSeen: now.Add(-3 * time.Second),
				Labels:       map[string]string{model.LabelExternal: "true"},
				Capabilities: []string{"external-checks", "plane:tcp", "plane:mtr"}},
		},
		Timestamp: now,
	}
}

// rowStartingWith returns the first line of a rendered table whose first column is name.
func rowStartingWith(out, name string) string {
	for l := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if strings.HasPrefix(l, name+" ") {
			return l
		}
	}
	return ""
}

func TestFormatTopology(t *testing.T) {
	var buf bytes.Buffer
	if err := formatTopology(&buf, sampleTopology()); err != nil {
		t.Fatalf("formatTopology: %v", err)
	}
	out := buf.String()

	for _, want := range []string{"NODE", "ZONE", "READY", "AGENT", "AGENT IP"} {
		if !strings.Contains(out, want) {
			t.Errorf("header missing %q in:\n%s", want, out)
		}
	}
	// node-1 has an agent
	if !strings.Contains(out, "node-1-kconmon-ng-agent-aaaaa") || !strings.Contains(out, "10.0.0.1") {
		t.Errorf("expected node-1 agent row, got:\n%s", out)
	}
	// node-3 has no agent => dashes
	node3 := rowStartingWith(out, "node-3")
	if node3 == "" {
		t.Fatalf("node-3 row missing:\n%s", out)
	}
	if !strings.Contains(node3, "no") {
		t.Errorf("node-3 should be not ready: %q", node3)
	}
	if !strings.Contains(node3, "-") {
		t.Errorf("node-3 should have dash for absent agent: %q", node3)
	}
}

// TestFormatTopologyListsAgentsWithoutANode: an external host has no Kubernetes Node, so it used to
// vanish from the table entirely. It gets its own row after the nodes, keyed by the name it
// registered under, with READY "-" because nothing reports readiness for a bare host.
func TestFormatTopologyListsAgentsWithoutANode(t *testing.T) {
	var buf bytes.Buffer
	if err := formatTopology(&buf, sampleTopology()); err != nil {
		t.Fatalf("formatTopology: %v", err)
	}
	out := buf.String()

	edge := rowStartingWith(out, "edge-01")
	if edge == "" {
		t.Fatalf("bare-host row for edge-01 missing:\n%s", out)
	}
	fields := strings.Fields(edge)
	want := []string{"edge-01", "office", "-", "edge-01-agent", "192.0.2.10"}
	if strings.Join(fields, " ") != strings.Join(want, " ") {
		t.Errorf("bare-host row = %v, want %v", fields, want)
	}
	// The row comes AFTER every node row, so a reader scanning the k8s fleet sees it unchanged.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "edge-01 ") {
		t.Errorf("bare-host row must be last, got last line %q in:\n%s", last, out)
	}
	if n := strings.Count(out, "edge-01-agent"); n != 1 {
		t.Errorf("edge-01-agent printed %d times, want exactly once:\n%s", n, out)
	}
}

func TestFormatAgents(t *testing.T) {
	var buf bytes.Buffer
	if err := formatAgents(&buf, sampleTopology()); err != nil {
		t.Fatalf("formatAgents: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"ID", "NODE", "POD IP", "ZONE", "EXTERNAL", "LAST SEEN"} {
		if !strings.Contains(out, want) {
			t.Errorf("header missing %q in:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "node-1-kconmon-ng-agent-aaaaa") {
		t.Errorf("expected agent id in output:\n%s", out)
	}
	if !strings.Contains(out, "ago") {
		t.Errorf("expected humanized last-seen in output:\n%s", out)
	}
}

// TestFormatAgentsExternalColumn pins the yes/- rendering of the external label, and that the
// column sits between ZONE and LAST SEEN (identity before age, like kubectl's own tables).
func TestFormatAgentsExternalColumn(t *testing.T) {
	var buf bytes.Buffer
	if err := formatAgents(&buf, sampleTopology()); err != nil {
		t.Fatalf("formatAgents: %v", err)
	}
	out := buf.String()

	header := strings.Fields(strings.SplitN(out, "\n", 2)[0])
	wantHeader := []string{"ID", "NODE", "POD", "IP", "ZONE", "EXTERNAL", "LAST", "SEEN"}
	if strings.Join(header, " ") != strings.Join(wantHeader, " ") {
		t.Errorf("header = %v, want %v", header, wantHeader)
	}

	edge := rowStartingWith(out, "edge-01-agent")
	if edge == "" {
		t.Fatalf("edge-01-agent row missing:\n%s", out)
	}
	if f := strings.Fields(edge); len(f) < 5 || f[4] != "yes" {
		t.Errorf("external agent row = %q, want EXTERNAL column \"yes\"", edge)
	}
	node1 := rowStartingWith(out, "node-1-kconmon-ng-agent-aaaaa")
	if f := strings.Fields(node1); len(f) < 5 || f[4] != "-" {
		t.Errorf("in-cluster agent row = %q, want EXTERNAL column \"-\"", node1)
	}
}

func TestFormatAgentsEmpty(t *testing.T) {
	var buf bytes.Buffer
	snap := &model.TopologySnapshot{}
	if err := formatAgents(&buf, snap); err != nil {
		t.Fatalf("formatAgents empty: %v", err)
	}
	if !strings.Contains(buf.String(), "ID") {
		t.Errorf("expected header even when no agents:\n%s", buf.String())
	}
}

func TestFormatCheckICMPSuccess(t *testing.T) {
	res := &model.CheckResult{
		Type:        model.CheckICMP,
		Success:     true,
		Source:      "node-1",
		Destination: "node-2",
		SourceZone:  "us-east-1a",
		DestZone:    "us-east-1b",
		Duration:    1500 * time.Microsecond,
		Details: map[string]any{
			"rtt":       float64(2 * time.Millisecond),
			"lossRatio": 0.0,
		},
	}
	var buf bytes.Buffer
	if err := formatCheck(&buf, res); err != nil {
		t.Fatalf("formatCheck: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "OK") {
		t.Errorf("expected OK status:\n%s", out)
	}
	if !strings.Contains(out, "node-1 -> node-2") {
		t.Errorf("expected route:\n%s", out)
	}
	if !strings.Contains(out, "rtt=2ms") {
		t.Errorf("expected rtt from details:\n%s", out)
	}
	if !strings.Contains(out, "loss=0%") {
		t.Errorf("expected loss from details:\n%s", out)
	}
}

// Every probe type must speak the same detail grammar: sent, recv, loss, rtt,
// then type-specific extras. This locks the uniform wording so a future
// formatter change cannot silently drift one type away from the others.
func TestFormatCheckUniformGrammar(t *testing.T) {
	cases := []struct {
		typ     model.CheckType
		success bool
		details map[string]any
		want    string
	}{
		{model.CheckICMP, true,
			map[string]any{"rtt": float64(2 * time.Millisecond), "lossRatio": 0.0},
			"sent=1 recv=1 loss=0% rtt=2ms"},
		{model.CheckICMP, false,
			map[string]any{"rtt": float64(time.Second), "lossRatio": 1.0},
			"sent=1 recv=0 loss=100% rtt=1s"},
		{model.CheckTCP, true,
			map[string]any{"connectTime": float64(time.Millisecond), "totalTime": float64(3 * time.Millisecond)},
			"sent=1 recv=1 loss=0% rtt=3ms connect=1ms"},
		{model.CheckTCP, false,
			map[string]any{"connectTime": float64(0), "totalTime": float64(time.Second)},
			"sent=1 recv=0 loss=100% rtt=1s connect=0s"},
		// 3.0.0+: a failed connect measured nothing and carries only its reason.
		{model.CheckTCP, false,
			map[string]any{"connectTime": float64(0), "totalTime": float64(0), "reason": "refused"},
			"sent=1 recv=0 loss=100% reason=refused"},
		{model.CheckTCP, false,
			map[string]any{"connectTime": float64(time.Millisecond), "totalTime": float64(time.Second), "reason": "readiness_status"},
			"sent=1 recv=0 loss=100% rtt=1s connect=1ms reason=readiness_status"},
		{model.CheckUDP, true,
			map[string]any{"packetsSent": 5, "packetsRecv": 5, "lossRatio": 0.0,
				"meanRtt": float64(time.Millisecond), "jitter": float64(200 * time.Microsecond)},
			"sent=5 recv=5 loss=0% rtt=1ms jitter=200µs"},
		{model.CheckDNS, true,
			map[string]any{"host": "example.com", "resolver": "system", "duration": float64(4 * time.Millisecond)},
			"sent=1 recv=1 loss=0% rtt=4ms host=example.com resolver=system"},
		{model.CheckHTTP, true,
			map[string]any{"statusCode": 200, "totalTime": float64(9 * time.Millisecond),
				"ttfbTime": float64(5 * time.Millisecond), "connectTime": float64(time.Millisecond)},
			"sent=1 recv=1 loss=0% rtt=9ms ttfb=5ms connect=1ms status=200"},
	}
	for _, tc := range cases {
		res := &model.CheckResult{
			Type: tc.typ, Success: tc.success,
			Source: "a", Destination: "b", Details: tc.details,
		}
		var buf bytes.Buffer
		if err := formatCheck(&buf, res); err != nil {
			t.Fatalf("%s: formatCheck: %v", tc.typ, err)
		}
		if !strings.Contains(buf.String(), tc.want) {
			t.Errorf("%s: want detail line %q in output:\n%s", tc.typ, tc.want, buf.String())
		}
	}
}

func TestFormatCheckFailure(t *testing.T) {
	res := &model.CheckResult{
		Type:        model.CheckTCP,
		Success:     false,
		Source:      "node-1",
		Destination: "node-2",
		Duration:    50 * time.Millisecond,
		Error:       "connection refused",
	}
	var buf bytes.Buffer
	if err := formatCheck(&buf, res); err != nil {
		t.Fatalf("formatCheck: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "FAIL") {
		t.Errorf("expected FAIL:\n%s", out)
	}
	if !strings.Contains(out, "connection refused") {
		t.Errorf("expected error line:\n%s", out)
	}
}

func TestFormatCheckNilDetails(t *testing.T) {
	// Defensive: absent details must not panic.
	res := &model.CheckResult{
		Type:        model.CheckICMP,
		Success:     true,
		Source:      "a",
		Destination: "b",
	}
	var buf bytes.Buffer
	if err := formatCheck(&buf, res); err != nil {
		t.Fatalf("formatCheck nil details: %v", err)
	}
	if !strings.Contains(buf.String(), "OK") {
		t.Errorf("expected OK line:\n%s", buf.String())
	}
}

func TestFormatMTR(t *testing.T) {
	res := &model.CheckResult{
		Type:    model.CheckMTR,
		Success: true,
		Details: map[string]any{
			"target": "10.0.0.2",
			"hops": []any{
				map[string]any{"number": 1, "ip": "10.0.0.254", "rtt": float64(500 * time.Microsecond), "lossRatio": 0.0},
				map[string]any{"number": 2, "ip": "*", "rtt": float64(0), "lossRatio": 1.0},
				map[string]any{"number": 3, "ip": "10.0.0.2", "rtt": float64(2 * time.Millisecond), "lossRatio": 0.0},
			},
		},
	}
	var buf bytes.Buffer
	if err := formatMTR(&buf, res); err != nil {
		t.Fatalf("formatMTR: %v", err)
	}
	out := buf.String()
	// Silent hops render as "no reply" with dashes (a probe timeout is not a
	// latency measurement), and a verdict line states whether the target was
	// reached — that is the actual answer of a trace.
	for _, want := range []string{
		"HOP", "IP", "RTT", "LOSS",
		"10.0.0.254", "10.0.0.2", "500µs",
		"no reply",
		"reached 10.0.0.2 at hop 3",
		"1 silent hop",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in mtr output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "100%") {
		t.Errorf("silent hop must not render a fake 100%% loss figure:\n%s", out)
	}
}

func TestFormatMTRNoHops(t *testing.T) {
	res := &model.CheckResult{Type: model.CheckMTR, Success: false, Error: "MTR traceroute: timeout"}
	var buf bytes.Buffer
	if err := formatMTR(&buf, res); err != nil {
		t.Fatalf("formatMTR: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "timeout") {
		t.Errorf("expected error line:\n%s", out)
	}
	if !strings.Contains(out, "no hops") {
		t.Errorf("expected no-hops notice:\n%s", out)
	}
}

func TestWriteJSON(t *testing.T) {
	var buf bytes.Buffer
	if err := writeJSON(&buf, []byte(`{"a":1,"b":[2,3]}`)); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "\"a\": 1") {
		t.Errorf("expected indented json:\n%s", out)
	}
}

func TestWriteJSONInvalidPassthrough(t *testing.T) {
	var buf bytes.Buffer
	if err := writeJSON(&buf, []byte(`not json`)); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	if !strings.Contains(buf.String(), "not json") {
		t.Errorf("expected verbatim passthrough:\n%s", buf.String())
	}
}

func TestFormatCheckPMTUBlackhole(t *testing.T) {
	res := &model.CheckResult{
		Type: model.CheckPMTU, Success: false, Source: "node-1", Destination: "node-2",
		Error: "path MTU black hole: 1500-byte datagrams are lost with no ICMP frag-needed, 1400 bytes cross",
		Details: map[string]any{
			"probeMtu": 1500.0, "pathMtu": 1400.0, "verdict": "blackhole", "steps": 14.0,
		},
	}
	var buf bytes.Buffer
	if err := formatCheck(&buf, res); err != nil {
		t.Fatalf("formatCheck: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"FAIL", "pmtu", "verdict=blackhole", "path_mtu=1400", "probe_mtu=1500", "datagrams=14"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// The DNS and HTTP checkers report one detail per host or URL, as an array; the table must print a
// line for each so a failing host or URL can be told apart without -o json.
func TestFormatCheckPrintsEveryDNSAndHTTPTarget(t *testing.T) {
	cases := []struct {
		typ     model.CheckType
		success bool
		details any
		want    []string
	}{
		{model.CheckDNS, false,
			[]map[string]any{
				{"host": "kubernetes.default", "resolver": "system", "duration": float64(2 * time.Millisecond),
					"resolvedIps": []string{"10.96.0.1"}},
				{"host": "nx.example", "resolver": "system", "duration": float64(5 * time.Millisecond)},
			},
			[]string{
				"sent=1 recv=1 loss=0% rtt=2ms host=kubernetes.default resolver=system ips=10.96.0.1",
				"sent=1 recv=0 loss=100% rtt=5ms host=nx.example resolver=system",
			}},
		{model.CheckHTTP, false,
			[]map[string]any{
				{"url": "http://a.example/", "statusCode": 200, "totalTime": float64(9 * time.Millisecond),
					"ttfbTime": float64(5 * time.Millisecond), "connectTime": float64(time.Millisecond)},
				{"url": "http://b.example/", "statusCode": 503, "statusMismatch": true,
					"totalTime": float64(4 * time.Millisecond)},
			},
			[]string{
				"sent=1 recv=1 loss=0% rtt=9ms ttfb=5ms connect=1ms status=200 url=http://a.example/",
				"sent=1 recv=0 loss=100% rtt=4ms ttfb=0s connect=0s status=503 url=http://b.example/",
			}},
	}
	for _, tc := range cases {
		res := &model.CheckResult{Type: tc.typ, Success: tc.success, Source: "a", Details: tc.details}
		var buf bytes.Buffer
		if err := formatCheck(&buf, res); err != nil {
			t.Fatalf("%s: formatCheck: %v", tc.typ, err)
		}
		for _, want := range tc.want {
			if !strings.Contains(buf.String(), "  "+want+"\n") {
				t.Errorf("%s: want detail line %q in output:\n%s", tc.typ, want, buf.String())
			}
		}
	}
}

// The controller's snapshot comes out of a map, so its order changes per call; the tables sort, so
// two runs print the same rows in the same order.
func TestFormatTopologyAndAgentsSortRows(t *testing.T) {
	shuffled := sampleTopology()
	shuffled.Nodes = []model.NodeInfo{shuffled.Nodes[2], shuffled.Nodes[0], shuffled.Nodes[1]}
	shuffled.Agents = append(shuffled.Agents, model.AgentInfo{ID: "bastion-agent", NodeName: "bastion",
		Labels: map[string]string{model.LabelExternal: "true"}})
	shuffled.Agents = []model.AgentInfo{shuffled.Agents[2], shuffled.Agents[1], shuffled.Agents[3], shuffled.Agents[0]}

	firstColumn := func(out string) string {
		var col []string
		for i, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if i > 0 {
				col = append(col, strings.Fields(l)[0])
			}
		}
		return strings.Join(col, " ")
	}
	var buf bytes.Buffer
	if err := formatTopology(&buf, shuffled); err != nil {
		t.Fatal(err)
	}
	if got, want := firstColumn(buf.String()), "node-1 node-2 node-3 bastion edge-01"; got != want {
		t.Errorf("topology rows = %q, want %q", got, want)
	}
	buf.Reset()
	if err := formatAgents(&buf, shuffled); err != nil {
		t.Fatal(err)
	}
	if got, want := firstColumn(buf.String()),
		"bastion-agent edge-01-agent node-1-kconmon-ng-agent-aaaaa node-2-kconmon-ng-agent-bbbbb"; got != want {
		t.Errorf("agents rows = %q, want %q", got, want)
	}
}

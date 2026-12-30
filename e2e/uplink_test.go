//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// The uplink and episode-trace case of the stand (card uplink-trace, cell E1). stand.sh uplink puts
// a router container and an anchor behind it on their own docker network, routes the anchor's
// network through the router on every node, installs the chart with that anchor (pod network, then
// agent.hostNetwork), and runs this test once per mode. The test adds 10% netem loss on one worker's
// eth0 and asserts:
//   - the uplink series are there: the gateway discovered (the router, the first hop past the node),
//     the anchor answering, packets counted to both and to the near peers;
//   - the agent runs with no capability (CapEff 0, nothing added in the pod spec);
//   - `kubectl kconmon traces --node <worker>` lists a trace the worker took within uplinkListBudget
//     of the onset, its report states the mode, and its text carries the mtr header.
// What the routers past the node answer a pod is recorded, not assumed: an anchor trace either
// reaches the anchor with the router answering at its hop, or marks the hops past the node silent
// (a CNI that does not SNAT the pod toward the anchor). hostNetwork must reach it.

const (
	uplinkLoss = "10%"
	// The card's two minutes from the onset to a listed trace, with the stand's 30-cycle traces
	// (stand-uplink-values.yaml): the 60s trigger window fills in well under a minute at 10%.
	uplinkListBudget = 2 * time.Minute
	// Gateway discovery walks at agent start and every 10m; the info series appears after the first.
	uplinkSeriesBudget = 3 * time.Minute
)

type uplinkEnv struct {
	stand  *chaosStand
	mode   string // pod | host
	anchor string // the anchor's address
	router string // the router's address on the kind network
	cli    string // kubectl-kconmon
	out    string
}

type uplinkTraceRecord struct {
	ID                 string    `json:"id"`
	Source             string    `json:"source"`
	DestinationKind    string    `json:"destination_kind"`
	DestinationName    string    `json:"destination_name,omitempty"`
	DestinationAddress string    `json:"destination_address"`
	Mode               string    `json:"mode"`
	NetworkMode        string    `json:"network_mode"`
	Cycles             int       `json:"cycles"`
	Trigger            string    `json:"trigger"`
	Start              time.Time `json:"start"`
	End                time.Time `json:"end"`
	Reached            bool      `json:"reached"`
	HopsPastNodeSilent bool      `json:"hops_past_node_silent,omitempty"`
	Hops               []string  `json:"hops"`
}

type uplinkRecord struct {
	CNI          string              `json:"cni"`
	Mode         string              `json:"mode"`
	Victim       string              `json:"victim"`
	VictimIP     string              `json:"victim_ip"`
	Router       string              `json:"router"`
	Anchor       string              `json:"anchor"`
	Gateway      map[string]string   `json:"gateway_info"`
	AnchorInfo   map[string]string   `json:"anchor_info"`
	CapEff       string              `json:"cap_eff"`
	Onset        time.Time           `json:"onset"`
	ListedAfter  string              `json:"listed_after,omitempty"`
	Traces       []uplinkTraceRecord `json:"traces"`
	RouterAnswer string              `json:"router_answers_pod"`
}

func uplinkFromEnv(t *testing.T) uplinkEnv {
	t.Helper()
	mode := os.Getenv("KCONMON_UPLINK_MODE")
	if mode == "" {
		t.Skip("KCONMON_UPLINK_MODE not set; e2e/stand/stand.sh uplink runs this test")
	}
	e := uplinkEnv{
		stand: &chaosStand{kubeconfig: os.Getenv("KCONMON_STAND_KUBECONFIG"), cni: os.Getenv("KCONMON_STAND_CNI"), logf: t.Logf},
		mode:  mode, anchor: os.Getenv("KCONMON_UPLINK_ANCHOR"), router: os.Getenv("KCONMON_UPLINK_ROUTER"),
		cli: os.Getenv("KCONMON_KUBECTL_KCONMON"), out: os.Getenv("KCONMON_UPLINK_OUT"),
	}
	if e.stand.kubeconfig == "" || e.anchor == "" || e.router == "" || e.cli == "" || e.out == "" ||
		(mode != "pod" && mode != "host") {
		t.Fatal("KCONMON_STAND_KUBECONFIG, KCONMON_UPLINK_ANCHOR, KCONMON_UPLINK_ROUTER, KCONMON_KUBECTL_KCONMON, " +
			"KCONMON_UPLINK_OUT and KCONMON_UPLINK_MODE (pod|host) must be set")
	}
	if err := e.stand.loadNodes(); err != nil {
		t.Fatal(err)
	}
	return e
}

// infoLabels returns the labels of the victim's kconmon_ng_uplink_target_info sample for target.
func infoLabels(exposition, node, target string) map[string]string {
	lines := metricSamples(exposition, "kconmon_ng_uplink_target_info", map[string]string{"source_node": node, "target": target})
	if len(lines) == 0 {
		return nil
	}
	l := lines[0]
	open, end := strings.Index(l, "{"), strings.LastIndex(l, "}")
	if open < 0 || end < open {
		return nil
	}
	labels := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+)="([^"]*)"`).FindAllStringSubmatch(l[open+1:end], -1) {
		labels[m[1]] = m[2]
	}
	return labels
}

func (e uplinkEnv) traces(node string) ([]model.TraceReport, error) {
	args := []string{"traces", "-o", "json", "-n", standNamespace, "--kubeconfig", e.stand.kubeconfig}
	if node != "" {
		args = append(args, "--node", node)
	}
	out, err := runCmd(90*time.Second, "", e.cli, args...)
	if err != nil {
		return nil, err
	}
	var list struct {
		Traces []model.TraceReport `json:"traces"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("decode traces: %w: %.200s", err, out)
	}
	return list.Traces, nil
}

func traceRecord(r model.TraceReport) uplinkTraceRecord {
	rec := uplinkTraceRecord{ID: r.ID, Source: r.SourceNode, DestinationKind: r.Destination.Kind,
		DestinationName: r.Destination.Name, DestinationAddress: r.Destination.Address, Mode: r.Mode,
		NetworkMode: r.NetworkMode, Cycles: r.Cycles, Start: r.Start, End: r.End, Reached: r.Reached,
		HopsPastNodeSilent: r.HopsPastNodeSilent, Trigger: r.Trigger.Kind + " " + r.Trigger.Target}
	for _, h := range r.Hops {
		addr := h.Address
		if addr == "" {
			addr = "???"
		}
		rec.Hops = append(rec.Hops, fmt.Sprintf("%d %s %.1f%%", h.Number, addr, h.LossRatio*100))
	}
	return rec
}

// A peer disappearing during the rolling upgrade can start an episode and put
// even a healthy anchor on its 15m cooldown. Start the fixed victim once after
// all its peers have rolled. Never retry an injection or reset an active test.
func (s *chaosStand) freshUplinkAgent(t *testing.T, victim string) chaosAgent {
	t.Helper()
	if _, err := s.kubectl("-n", standNamespace, "rollout", "status", "daemonset/"+standRelease+"-agent", "--timeout=80s"); err != nil {
		t.Fatal(err)
	}
	agents, err := s.agents()
	if err != nil {
		t.Fatal(err)
	}
	old := agents[victim]
	if !old.Ready || old.Pod == "" || old.UID == "" {
		t.Fatalf("no ready agent on %s after rollout: %+v", victim, old)
	}
	if _, err = s.kubectl("-n", standNamespace, "delete", "pod", old.Pod, "--wait=false"); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.waitForAgentReplacement(victim, old)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("uplink setup on %s: replaced rollout pod %s with %s", victim, old.Pod, fresh.Pod)
	return fresh
}

func (rec *uplinkRecord) pendingSeries(text string) string {
	rec.Gateway = infoLabels(text, rec.Victim, "gateway")
	rec.AnchorInfo = infoLabels(text, rec.Victim, "stand-anchor")
	if rec.Gateway["state"] != "ok" || rec.AnchorInfo["state"] != "ok" {
		return fmt.Sprintf("gateway %v, anchor %v", rec.Gateway, rec.AnchorInfo)
	}
	return rec.pendingPackets(text, false)
}

// The first classified peer burst and the two uplink bursts are scheduled
// independently. Require all three counters on the same scrape before tc.
func (rec *uplinkRecord) pendingPackets(text string, podNoSNAT bool) string {
	for _, sel := range []map[string]string{
		{"source_node": rec.Victim, "target": "gateway"},
		{"source_node": rec.Victim, "target": "stand-anchor"},
		{"source_node": rec.Victim, "peer_scope": "near"},
	} {
		family := "kconmon_ng_uplink_packets_sent_total"
		if sel["peer_scope"] != "" {
			family = "kconmon_ng_peer_packets_sent_total"
		} else if podNoSNAT {
			continue
		}
		if v, ok := metricValue(text, family, sel); !ok || !(v > 0) {
			return fmt.Sprintf("%s%v: %v (present %v), want counted packets", family, sel, v, ok)
		}
	}
	return ""
}

func standUplink(t *testing.T) {
	e := uplinkFromEnv(t)
	s := e.stand
	workers := s.plainWorkers()
	if len(workers) == 0 {
		t.Fatal("no plain worker on the stand")
	}
	victim := workers[0]
	rec := &uplinkRecord{CNI: s.cni, Mode: e.mode, Victim: victim.Name, VictimIP: victim.IP, Router: e.router, Anchor: e.anchor}
	defer func() {
		data, _ := json.MarshalIndent(rec, "", "  ")
		path := filepath.Join(e.out, fmt.Sprintf("uplink-%s-%s.json", s.cni, e.mode))
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Errorf("write %s: %v", path, err)
		}
		t.Logf("uplink record: %s", path)
	}()

	agent := s.freshUplinkAgent(t, victim.Name)
	agents, err := s.agents()
	if err != nil {
		t.Fatal(err)
	}
	if current := agents[victim.Name]; current.UID != agent.UID || !current.Ready {
		t.Fatalf("agent on %s changed after setup: %+v", victim.Name, current)
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		logs, logErr := s.kubectl("-n", standNamespace, "logs", agent.Pod, "-c", "agent")
		if logErr != nil {
			t.Logf("agent logs: %v", logErr)
			return
		}
		for line := range strings.SplitSeq(logs, "\n") {
			if strings.Contains(line, "episode trace") {
				t.Logf("uplink onset %s: %s", rec.Onset.UTC(), line)
			}
		}
	})
	if (e.mode == "host") != (agent.IP == victim.IP) {
		t.Fatalf("mode %s but the agent on %s has pod IP %s (node %s)", e.mode, victim.Name, agent.IP, victim.IP)
	}

	// No capability: none added in the pod spec, none effective in the process.
	spec, err := s.kubectl("-n", standNamespace, "get", "pod", agent.Pod, "-o", "jsonpath={.spec.containers[*].securityContext.capabilities.add}")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(spec) != "" {
		t.Errorf("agent pod %s adds capabilities: %s", agent.Pod, spec)
	}
	caps, err := s.nodeSh(victim.Name, `pid=$(pgrep -f '^kconmon-ng-agent' | head -n 1); grep -E '^Cap(Eff|Prm)' /proc/$pid/status`)
	if err != nil {
		t.Fatal(err)
	}
	for l := range strings.SplitSeq(caps, "\n") {
		f := strings.Fields(l)
		if len(f) == 2 && f[0] == "CapEff:" {
			rec.CapEff = f[1]
		}
		if len(f) == 2 && strings.Trim(f[1], "0") != "" {
			t.Errorf("agent on %s has capabilities: %s", victim.Name, l)
		}
	}
	if rec.CapEff == "" {
		t.Errorf("no CapEff line for the agent on %s: %q", victim.Name, caps)
	}

	// The uplink series before the fault: gateway found, anchor answering, packets counted.
	deadline := time.Now().Add(uplinkSeriesBudget)
	var text, why string
	for {
		text, err = s.agentMetricsText(agent.IP)
		if err != nil {
			why = err.Error()
		} else {
			why = rec.pendingSeries(text)
		}
		if why == "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Second)
	}
	t.Logf("uplink-info %s %s: gateway %v anchor %v", s.cni, e.mode, rec.Gateway, rec.AnchorInfo)
	podNoSNAT := false
	if why != "" {
		// A pod whose packets to the anchor leave unSNATed never hears the router or the anchor: the
		// documented limit (no gateway by the walk, the anchor never answered). hostNetwork has no excuse.
		podNoSNAT = e.mode == "pod" && err == nil && rec.AnchorInfo["state"] == "never_answered"
		if !podNoSNAT {
			t.Fatalf("uplink series on %s not ready within %v: %s", victim.Name, uplinkSeriesBudget, why)
		}
		if pending := rec.pendingPackets(text, true); pending != "" {
			t.Fatalf("uplink series on %s not ready within %v: %s", victim.Name, uplinkSeriesBudget, pending)
		}
		t.Logf("uplink-limit %s pod: the anchor never answered a pod and the gateway is %v: hops past the node silent", s.cni, rec.Gateway)
	} else if rec.Gateway["address"] != e.router {
		t.Errorf("gateway of %s is %q, want the router %s (the first hop past the node)", victim.Name, rec.Gateway["address"], e.router)
	}

	// The fault: 10% loss out of the worker's uplink. Everything the node sends crosses eth0: the
	// encapsulated pair traffic, the uplink bursts, the replies to its peers' probes.
	rec.Onset = time.Now()
	if _, err := s.nodeSh(victim.Name, "tc qdisc replace dev eth0 root netem loss "+uplinkLoss); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := s.nodeSh(victim.Name, "tc qdisc del dev eth0 root"); err != nil {
			t.Errorf("restore eth0 on %s: %v", victim.Name, err)
		}
	})

	var own []model.TraceReport
	for {
		list, err := e.traces(victim.Name)
		if err != nil {
			t.Logf("traces: %v", err)
		}
		own = own[:0]
		for _, r := range list {
			if r.SourceNode == victim.Name && !r.Start.Before(rec.Onset) {
				own = append(own, r)
			}
		}
		if len(own) > 0 && rec.ListedAfter == "" {
			rec.ListedAfter = time.Since(rec.Onset).Round(time.Second).String()
		}
		// Past the first listing, wait for the anchor trace too (it may be the second of the episode).
		anchorDone := slices.ContainsFunc(own, func(r model.TraceReport) bool { return r.Destination.Kind == "anchor" })
		if (len(own) > 0 && (anchorDone || podNoSNAT)) || time.Since(rec.Onset) > 2*uplinkListBudget {
			break
		}
		time.Sleep(10 * time.Second)
	}
	for _, r := range own {
		rec.Traces = append(rec.Traces, traceRecord(r))
		t.Logf("uplink-trace %s %s: %+v", s.cni, e.mode, traceRecord(r))
	}
	if rec.ListedAfter == "" {
		t.Fatalf("no trace of %s listed by kubectl kconmon traces within %v of the onset", victim.Name, 2*uplinkListBudget)
	}
	if listed, _ := time.ParseDuration(rec.ListedAfter); listed > uplinkListBudget {
		t.Errorf("the first trace of %s was listed %s after the onset, want within %v", victim.Name, rec.ListedAfter, uplinkListBudget)
	}

	wantNet := map[string]string{"pod": "pod", "host": "host"}[e.mode]
	for _, r := range own {
		if r.NetworkMode != wantNet {
			t.Errorf("trace %s: network mode %q, want %q", r.ID, r.NetworkMode, wantNet)
		}
		if r.Mode != "icmp" && r.Mode != "udp" {
			t.Errorf("trace %s: mode %q, want icmp or udp", r.ID, r.Mode)
		}
		for node, a := range agents {
			if e.mode == "pod" && r.Destination.Kind == "peer" && r.Destination.Address == a.IP {
				t.Errorf("trace %s aims at %s's pod IP %s, not its node address", r.ID, node, a.IP)
			}
		}
	}

	// The anchor trace is the one with a router past the node.
	rec.RouterAnswer = "no anchor trace"
	if i := slices.IndexFunc(own, func(r model.TraceReport) bool { return r.Destination.Kind == "anchor" }); i >= 0 {
		r := own[i]
		routerHop := slices.ContainsFunc(r.Hops, func(h model.TraceHop) bool {
			return h.Address == e.router || slices.Contains(h.Others, e.router)
		})
		switch {
		case routerHop && r.Reached:
			rec.RouterAnswer = "yes"
		case r.HopsPastNodeSilent:
			rec.RouterAnswer = "no (hops past the node silent)"
		default:
			rec.RouterAnswer = fmt.Sprintf("unclear: router hop %v, reached %v", routerHop, r.Reached)
		}
		if e.mode == "host" && rec.RouterAnswer != "yes" {
			t.Errorf("host network anchor trace %s: router %s answered %v, reached %v; want both", r.ID, e.router, routerHop, r.Reached)
		}
		if e.mode == "pod" && rec.RouterAnswer != "yes" && !r.HopsPastNodeSilent {
			t.Errorf("pod network anchor trace %s neither reached past the router nor says the hops are silent: %+v", r.ID, traceRecord(r))
		}
	} else if !podNoSNAT {
		t.Errorf("no anchor trace from %s within %v of the onset", victim.Name, 2*uplinkListBudget)
	}
	t.Logf("uplink-e1 %s %s: listed after %s, router answers a %s: %s", s.cni, e.mode, rec.ListedAfter, wantNet, rec.RouterAnswer)

	// The report text a provider gets: the header names the mode, the body is mtr -r.
	if len(own) > 0 {
		out, err := runCmd(90*time.Second, "", e.cli, "traces", "--text", "--node", victim.Name, "-n", standNamespace, "--kubeconfig", s.kubeconfig)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"# " + own[0].ID, wantNet + " network", "Trigger: ", "Start: ", "HOST: ", "Loss%"} {
			if !strings.Contains(out, want) {
				t.Errorf("traces --text lacks %q:\n%s", want, out)
			}
		}
	}
}

// A freshly Ready agent can publish both target states before it classifies a
// peer as near. No partial scrape may arm the loss injection.
func TestUplinkReadiness(t *testing.T) {
	const targets = `kconmon_ng_uplink_target_info{source_node="w",target="gateway",state="ok"} 1
kconmon_ng_uplink_target_info{source_node="w",target="stand-anchor",state="ok"} 1
`
	const gateway = "kconmon_ng_uplink_packets_sent_total{source_node=\"w\",target=\"gateway\"} 10\n"
	const anchor = "kconmon_ng_uplink_packets_sent_total{source_node=\"w\",target=\"stand-anchor\"} 10\n"
	const near = "kconmon_ng_peer_packets_sent_total{source_node=\"w\",peer_scope=\"near\"} "
	rec := &uplinkRecord{Victim: "w"}
	for _, partial := range []string{
		targets + gateway + anchor,
		targets + gateway + anchor + near + "0",
		targets + gateway + anchor + strings.Replace(near, "near", "far", 1) + "5",
		targets + gateway + near + "5",
		targets + anchor + near + "5",
		gateway + anchor + near + "5",
	} {
		if rec.pendingSeries(partial) == "" {
			t.Errorf("accepted incomplete scrape %q", partial)
		}
	}
	if rec.pendingPackets("", true) == "" || rec.pendingPackets(near+"5", true) != "" {
		t.Error("without SNAT the near peer counter is still required")
	}
	if why := rec.pendingSeries(targets + gateway + anchor + near + "5"); why != "" {
		t.Errorf("complete scrape rejected: %s", why)
	}
}

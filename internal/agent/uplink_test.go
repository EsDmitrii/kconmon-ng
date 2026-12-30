package agent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// scriptedPeerChecker answers every peer with what its node name maps to.
type scriptedPeerChecker struct {
	typ     model.CheckType
	results map[string]model.CheckResult
}

func (c *scriptedPeerChecker) Name() model.CheckType           { return c.typ }
func (c *scriptedPeerChecker) MaxProbeDuration() time.Duration { return 10 * time.Millisecond }
func (c *scriptedPeerChecker) Check(_ context.Context, t checker.Target) model.CheckResult { //nolint:gocritic // the interface
	r := c.results[t.NodeName]
	r.Type = c.typ
	return r
}

func bucket(t *testing.T, m *metrics.PrometheusMetrics, scope string) (sent, received float64) {
	t.Helper()
	return testutil.ToFloat64(m.Uplink.PeerPacketsSent.WithLabelValues("n08", "z1", scope)),
		testutil.ToFloat64(m.Uplink.PeerPacketsRecv.WithLabelValues("n08", "z1", scope))
}

// U9, Go side: the buckets sum udp and icmp packets per scope; a lost peer is in neither, and a peer
// without a known gateway is far.
func TestPeerPacketBuckets(t *testing.T) {
	m := metrics.NewPrometheusMetrics("test", prometheus.NewRegistry())
	s := NewScheduler(checker.Target{AgentID: "n08-a", NodeName: "n08", Zone: "z1"}, nil)
	s.SetSelfMetrics(m)
	s.setUplinkGateway(func() string { return "213.133.96.127" })
	s.UpdatePeers([]checker.Target{
		{AgentID: "n09-a", NodeName: "n09", Zone: "z1", Gateway: "213.133.96.127"},             // near
		{AgentID: "n10-a", NodeName: "n10", Zone: "z1", Gateway: "88.198.126.65"},              // far
		{AgentID: "n11-a", NodeName: "n11", Zone: "z1"},                                        // far: no gateway
		{AgentID: "n03-a", NodeName: "n03", Zone: "z1", Gateway: "213.133.96.127", Lost: true}, // hung
	})
	udp := &scriptedPeerChecker{typ: model.CheckUDP, results: map[string]model.CheckResult{
		"n09": {Success: true, Details: &model.UDPDetails{PacketsSent: 10, PacketsRecv: 10}},
		"n10": {Success: false, Details: &model.UDPDetails{PacketsSent: 10, PacketsRecv: 9}},
		"n11": {Success: true, Details: &model.UDPDetails{PacketsSent: 10, PacketsRecv: 10}},
		"n03": {Success: false, Details: &model.UDPDetails{PacketsSent: 10, PacketsRecv: 0}},
	}}
	icmp := &scriptedPeerChecker{typ: model.CheckICMP, results: map[string]model.CheckResult{
		"n09": {Success: true, Details: &model.ICMPDetails{}},
		"n10": {Success: false, Details: &model.ICMPDetails{LossRatio: 1}},
		"n11": {Success: false}, // the socket failed before an echo left: no packet to count
		"n03": {Success: false, Details: &model.ICMPDetails{LossRatio: 1}},
	}}
	s.runCheckerOnce(context.Background(), udp)
	s.runCheckerOnce(context.Background(), icmp)

	if sent, recv := bucket(t, m, model.PeerScopeNear); sent != 11 || recv != 11 {
		t.Errorf("near %v/%v, want 11/11", sent, recv)
	}
	if sent, recv := bucket(t, m, model.PeerScopeFar); sent != 21 || recv != 19 {
		t.Errorf("far %v/%v, want 21/19 (n10 and n11, never the lost n03)", sent, recv)
	}
}

// With the uplink checker off nothing is bucketed, and a node whose gateway is unknown has no near
// bucket at all: an older controller (no gateways relayed) turns codes 3 and 4 into 5.
func TestPeerPacketBucketsOffAndUndiscovered(t *testing.T) {
	m := metrics.NewPrometheusMetrics("test", prometheus.NewRegistry())
	s := NewScheduler(checker.Target{AgentID: "n08-a", NodeName: "n08", Zone: "z1"}, nil)
	s.SetSelfMetrics(m)
	s.UpdatePeers([]checker.Target{{AgentID: "n09-a", NodeName: "n09", Zone: "z1", Gateway: "213.133.96.127"}})
	udp := &scriptedPeerChecker{typ: model.CheckUDP, results: map[string]model.CheckResult{
		"n09": {Success: true, Details: &model.UDPDetails{PacketsSent: 10, PacketsRecv: 10}},
	}}
	s.runCheckerOnce(context.Background(), udp)
	if n := testutil.CollectAndCount(m.Uplink.PeerPacketsSent); n != 0 {
		t.Fatalf("%d bucket series with the uplink checker off", n)
	}
	s.setUplinkGateway(func() string { return "" })
	s.runCheckerOnce(context.Background(), udp)
	if n := testutil.CollectAndCount(m.Uplink.PeerPacketsSent); n != 1 {
		t.Fatalf("%d bucket series, want far only", n)
	}
	if sent, _ := bucket(t, m, model.PeerScopeFar); sent != 10 {
		t.Fatalf("far sent %v", sent)
	}
}

// Version skew: a controller older than the fields relays no host_ip and no gateway; the peers are
// probed as before with an empty Gateway, which PeerScope puts in far.
func TestProtoToTargetsWithAndWithoutUplinkFields(t *testing.T) {
	got := protoToTargets([]*pb.AgentMeta{
		{Id: "n09-a", NodeName: "n09", PodIp: "10.0.0.9", HostIp: "138.199.240.9", UplinkGateway: "213.133.96.127"},
		{Id: "n10-a", NodeName: "n10", PodIp: "10.0.0.10"},
	}, checker.PeerPorts{HTTP: 8080, UDP: 9090})
	if got[0].HostIP != "138.199.240.9" || got[0].Gateway != "213.133.96.127" {
		t.Fatalf("new controller: %+v", got[0])
	}
	if got[1].HostIP != "" || got[1].Gateway != "" || got[1].PodIP != "10.0.0.10" {
		t.Fatalf("old controller: %+v", got[1])
	}
}

func TestUplinkRoundReachesTheSeries(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.NewPrometheusMetrics("kconmon_ng", reg)
	h := NewResultHandler(m, checker.Target{NodeName: "n10"})
	via := []model.UplinkVia{{Target: "t1", Via: "gateway"}, {Target: "t2", Via: "local"}}
	round := func(gw string, sent, recv int) {
		h(model.CheckResult{Type: model.CheckUplink, Success: true, Source: "n10", SourceZone: "z2",
			Details: &model.UplinkDetails{Via: via, Targets: []model.UplinkTarget{
				{Name: "gateway", Kind: "gateway", Address: gw, Discovery: "route", State: "ok", Counted: true, Sent: sent, Received: recv},
				{Name: "cloudflare", Kind: "anchor", Address: "1.1.1.1", Discovery: "static", State: "never_answered"},
				{Name: "hetzner", Kind: "anchor", Address: "185.12.64.1", Discovery: "static", State: "ok", Dropped: "late"},
			}}})
	}
	round("213.133.96.127", 10, 9)
	via = []model.UplinkVia{{Target: "t1", Via: "local"}}
	round("213.133.96.200", 10, 10)
	// t1's path moved and t2 left: one series, the current one.
	if n := testutil.CollectAndCount(m.Uplink.ExternalVia); n != 1 {
		t.Fatalf("%d via series, want 1", n)
	}
	if v := testutil.ToFloat64(m.Uplink.ExternalVia.WithLabelValues("n10", "t1", "local")); v != 1 {
		t.Fatalf("t1 via local = %v", v)
	}

	want := `
# HELP kconmon_ng_uplink_packets_received_total ICMP echo replies this agent received from an uplink target inside its burst's deadline
# TYPE kconmon_ng_uplink_packets_received_total counter
kconmon_ng_uplink_packets_received_total{source_node="n10",source_zone="z2",target="gateway",target_kind="gateway"} 19
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "kconmon_ng_uplink_packets_received_total"); err != nil {
		t.Fatal(err)
	}
	// One info series per target: the gateway's old address is gone, the never-answered anchor has
	// an info series and no counters.
	if n := testutil.CollectAndCount(m.Uplink.TargetInfo); n != 3 {
		t.Fatalf("%d info series, want 3", n)
	}
	if v := testutil.ToFloat64(m.Uplink.TargetInfo.WithLabelValues("n10", "gateway", "gateway", "213.133.96.200", "route", "ok")); v != 1 {
		t.Fatalf("gateway info %v", v)
	}
	if n := testutil.CollectAndCount(m.Uplink.PacketsSent); n != 1 {
		t.Fatalf("%d sent series, want the gateway's only", n)
	}
	if v := testutil.ToFloat64(m.Uplink.BurstsDropped.WithLabelValues("n10", "late")); v != 2 {
		t.Fatalf("dropped bursts %v", v)
	}
	m.ForgetPlane("uplink")
	if n := testutil.CollectAndCount(m.Uplink.TargetInfo); n != 0 {
		t.Fatalf("%d info series after the plane was switched off", n)
	}
}

func TestUplinkCapabilityAndHostIP(t *testing.T) {
	cfg := config.DefaultConfig()
	if !slices.Contains(agentCapabilities(cfg), model.CapabilityPlanePrefix+"uplink") {
		t.Fatalf("capabilities %v", agentCapabilities(cfg))
	}
	cfg.Checkers.Uplink.Enabled = false
	if slices.Contains(agentCapabilities(cfg), model.CapabilityPlanePrefix+"uplink") {
		t.Fatal("plane:uplink advertised with the checker off")
	}

	t.Setenv(hostIPsEnv, "")
	if got := hostIPFor("10.0.0.10", false, false); got != "" {
		t.Fatalf("pod network without the env: %q", got)
	}
	if got := hostIPFor("138.199.240.10", true, false); got != "138.199.240.10" {
		t.Fatalf("host network without the env: %q", got)
	}
	t.Setenv(hostIPsEnv, "138.199.240.10,2a01:4f8::10")
	if got := hostIPFor("10.0.0.10", false, false); got != "138.199.240.10" {
		t.Fatalf("with the env: %q", got)
	}
}

// The counted uplink bursts feed the episode trigger: a gateway losing 30% opens an episode and is
// picked; a dropped or uncounted burst is not seen.
func TestUplinkBurstsFeedTheEpisodeTrigger(t *testing.T) {
	r := newTraceRig(t, defaultTraceLimits())
	s := NewScheduler(checker.Target{AgentID: "n10-a", NodeName: "n10"}, nil)
	s.SetEpisodeTracer(r.tracer)
	round := func(counted bool) {
		s.observeLocal(&model.CheckResult{Type: model.CheckUplink, Success: true, Details: &model.UplinkDetails{Targets: []model.UplinkTarget{
			{Name: "gateway", Kind: "gateway", Address: "213.133.96.127", State: "ok", Counted: counted, Sent: 10, Received: 7},
			{Name: "hetzner", Kind: "anchor", Address: "185.12.64.1", State: "never_answered"},
		}}})
	}
	round(false)
	r.tracer.mu.Lock()
	n := len(r.tracer.targets)
	r.tracer.mu.Unlock()
	if n != 0 {
		t.Fatalf("an uncounted burst reached the trigger: %d targets", n)
	}
	round(true)
	r.tracer.mu.Lock()
	w := r.tracer.targets[traceKindGateway+"/gateway"]
	_, anchor := r.tracer.targets[traceKindAnchor+"/hetzner"]
	open := r.tracer.episode != nil
	r.tracer.mu.Unlock()
	if w == nil || w.target.Address != "213.133.96.127" || anchor || !open {
		t.Fatalf("gateway window %+v, never-answered anchor seen %v, episode open %v", w, anchor, open)
	}
}

// Peers: traced at their node address in the pod network, placed near by the relayed gateway.
func TestEpisodeTracerPeerAddressAndScope(t *testing.T) {
	cfg := config.DefaultConfig()
	tr := newEpisodeTraces(cfg, &model.AgentInfo{NodeName: "n08", PodIP: "10.244.0.8"}, nil)
	s := NewScheduler(checker.Target{AgentID: "n08-a", NodeName: "n08"}, nil)
	s.setUplinkGateway(func() string { return "213.133.96.127" })
	s.wireUplinkTraces(tr)
	near := tr.peerTarget(&checker.Target{NodeName: "n09", PodIP: "10.244.0.9", HostIP: "138.199.240.9", Gateway: "213.133.96.127"})
	far := tr.peerTarget(&checker.Target{NodeName: "n10", PodIP: "10.244.0.10", Gateway: "88.198.126.65"})
	if near.Address != "138.199.240.9" || near.Scope != peerScopeNear {
		t.Fatalf("near peer %+v", near)
	}
	if far.Address != "" || far.Scope != peerScopeFar {
		t.Fatalf("far peer without host_ip %+v: a pod network trace must not aim at the pod IP", far)
	}
	host := newEpisodeTraces(cfg, &model.AgentInfo{NodeName: "n08", PodIP: "138.199.240.8",
		Labels: map[string]string{model.LabelHostNetwork: "true"}}, nil)
	if got := host.peerTarget(&checker.Target{NodeName: "n09", PodIP: "138.199.240.9"}); got.Address != "" {
		t.Fatalf("host network peer %+v", got)
	}
}

// A bare-host agent is in the host's own namespace: route discovery, and hop 1 of a walk is not the
// node there but the first router.
func TestUplinkEnvNetworkNamespace(t *testing.T) {
	t.Setenv("KCONMON_NG_HOST_NETWORK", "")
	t.Setenv("KCONMON_NG_POD_NAME", "kconmon-agent-x")
	if uplinkEnv().HostNetwork {
		t.Fatal("a pod-network agent read as host network")
	}
	t.Setenv("KCONMON_NG_HOST_NETWORK", "true")
	if !uplinkEnv().HostNetwork {
		t.Fatal("a hostNetwork pod read as pod network")
	}
	t.Setenv("KCONMON_NG_HOST_NETWORK", "")
	t.Setenv("KCONMON_NG_POD_NAME", "")
	if !uplinkEnv().HostNetwork {
		t.Fatal("a bare-host agent read as pod network")
	}
}

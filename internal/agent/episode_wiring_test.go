package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// attachTestTracer gives s an episode tracer on a fake clock that aims a peer's trace at its PodIP
// (the hostNetwork rule) and runs nothing until the test finishes it.
func attachTestTracer(t *testing.T, s *Scheduler) *traceRig {
	t.Helper()
	r := newTraceRig(t, defaultTraceLimits())
	r.tracer.peerAddress = func(p *checker.Target) string { return p.PodIP }
	s.SetEpisodeTracer(r.tracer)
	return r
}

// Only a peer's UDP, ICMP and TCP results feed the trigger: DNS, HTTP, external, PMTU and mtr
// failures trace nothing (MTR walks the path with small packets, which still cross a PMTU black
// hole), and an external target is no peer.
func TestTraceTriggerReadsOnlyPeerPacketChecks(t *testing.T) {
	peer := checker.Target{NodeName: "peer", PodIP: "10.0.0.2"}
	cases := []struct {
		name   string
		target checker.Target
		result model.CheckResult
		traced bool
	}{
		{"tcp", peer, model.CheckResult{Type: model.CheckTCP}, true},
		{"icmp", peer, model.CheckResult{Type: model.CheckICMP}, true},
		{"udp", peer, model.CheckResult{Type: model.CheckUDP, Details: &model.UDPDetails{PacketsSent: 10, PacketsRecv: 5}}, true},
		{"pmtu", peer, model.CheckResult{Type: model.CheckPMTU}, false},
		{"mtr", peer, model.CheckResult{Type: model.CheckMTR}, false},
		{"dns", peer, model.CheckResult{Type: model.CheckDNS}, false},
		{"external", checker.Target{NodeName: "ext", PodIP: "192.0.2.1", External: true}, model.CheckResult{Type: model.CheckTCP}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScheduler(checker.Target{AgentID: "a", NodeName: "self"}, nil)
			rig := attachTestTracer(t, s)
			for range 5 {
				s.observeTrace(&tc.target, &tc.result)
				rig.clock = rig.clock.Add(time.Second)
			}
			if got := len(rig.pending) > 0; got != tc.traced {
				t.Fatalf("traced %v, want %v", got, tc.traced)
			}
		})
	}
}

// In the pod network a peer's advertised address is its pod IP: it is never traced toward it.
func TestPodNetworkPeerIsNotTracedTowardItsPodIP(t *testing.T) {
	info := &model.AgentInfo{NodeName: "self", PodIP: "10.244.0.5"}
	tr := newEpisodeTraces(config.DefaultConfig(), info, nil)
	if got := tr.peerTarget(&checker.Target{NodeName: "peer", PodIP: "10.244.1.7"}); got.Address != "" {
		t.Fatalf("pod-network peer traced toward %q, want no address until its node address is known", got.Address)
	}
	info.Labels = map[string]string{model.LabelHostNetwork: "true"}
	tr = newEpisodeTraces(config.DefaultConfig(), info, nil)
	if got := tr.peerTarget(&checker.Target{NodeName: "peer", PodIP: "192.0.2.7", HostIP: "192.0.2.7"}); got.Address != "192.0.2.7" {
		t.Fatalf("hostNetwork peer traced toward %q, want its advertised node address", got.Address)
	}
	if got := tr.base(); got.NetworkMode != model.TraceNetworkHost || got.SourceNode != "self" {
		t.Fatalf("report base %+v, want a host-network report of node self", got)
	}
}

// A peer's episode trace feeds the mtr gauges through the scheduler's delivery, as an mtr result.
func TestPeerTraceFeedsTheMTRResult(t *testing.T) {
	var got []model.CheckResult
	s := NewScheduler(checker.Target{AgentID: "a", NodeName: "self"}, func(r model.CheckResult) { got = append(got, r) })
	rig := attachTestTracer(t, s)
	s.UpdatePeers([]checker.Target{{AgentID: "id-p", NodeName: "peer", PodIP: "10.0.0.2"}})
	failing := &fakeChecker{name: model.CheckTCP, result: model.CheckResult{Error: "tcp failed"}}
	s.runCheckerOnce(context.Background(), failing)
	s.runCheckerOnce(context.Background(), failing)
	got = nil
	rig.finishAll()
	if len(got) != 1 || got[0].Type != model.CheckMTR || got[0].Destination != "peer" {
		t.Fatalf("delivered %+v, want one mtr result for peer", got)
	}
	d, ok := got[0].Details.(*model.MTRDetails)
	if !ok || !d.Reached || len(d.Hops) != 1 || d.Hops[0].IP != "10.0.0.2" {
		t.Fatalf("mtr details %+v", got[0].Details)
	}
}

// The controller's reverse trace task starts a trace under the per-target cooldown and answers at
// once; the report carries "reverse of <id>".
func TestReverseTraceTask(t *testing.T) {
	rig := newTraceRig(t, defaultTraceLimits())
	e := &TaskExecutor{source: checker.Target{AgentID: "id-a", NodeName: "a"}, traces: rig.tracer}
	req := &pb.TaskRequest{TaskId: "t1", CheckType: string(model.CheckMTR), Trace: &pb.TraceSpec{
		DestinationAddress: "192.0.2.10", DestinationName: "n10", Cycles: 200, Size: 1000,
		IntervalNs: int64(time.Second), ReverseOf: "rep-1",
	}}
	if res := e.executeOne(context.Background(), req); !res.GetSuccess() {
		t.Fatalf("first reverse task refused: %s", res.GetError())
	}
	if res := e.executeOne(context.Background(), req); res.GetSuccess() {
		t.Fatal("a second reverse trace toward n10 inside 15m was started")
	}
	rig.finishAll()
	reps := rig.ring.reports()
	if len(reps) != 1 {
		t.Fatalf("%d reports, want 1", len(reps))
	}
	raw, _ := json.Marshal(reps[0].Trigger)
	if reps[0].Trigger.Kind != traceKindReverse || reps[0].Trigger.Detail != "of rep-1" ||
		reps[0].Destination.Name != "n10" || reps[0].Destination.Address != "192.0.2.10" {
		t.Fatalf("reverse report trigger %s destination %+v", raw, reps[0].Destination)
	}
}

func TestMixedNetworkPeer(t *testing.T) {
	info := model.AgentInfo{Labels: map[string]string{model.LabelHostNetwork: "true"}}
	tr := newEpisodeTraces(config.DefaultConfig(), &info, nil)
	peer := checker.Target{NodeName: "n2", PodIP: "10.244.0.2", HostIP: "192.0.2.2"}
	if got := tr.peerTarget(&peer); got.Address != peer.HostIP {
		t.Errorf("tracing %s instead of peer node %s", got.Address, peer.HostIP)
	}
}

func TestBareHostTraceMode(t *testing.T) {
	t.Setenv("KCONMON_NG_POD_NAME", "")
	t.Setenv("KCONMON_NG_HOST_NETWORK", "")
	cfg := config.DefaultConfig()
	cfg.Agent.AdvertiseAddress = "192.0.2.1"
	info, err := resolveIdentity(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tr := newEpisodeTraces(cfg, &info, nil)
	if got := tr.base().NetworkMode; got != model.TraceNetworkHost {
		t.Errorf("bare host report says %s", got)
	}
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// newEpisodeTraces builds the agent's episode tracer and its ring (uplink card 4.3, 4.4).
func newEpisodeTraces(cfg *config.Config, info *model.AgentInfo, m *metrics.PrometheusMetrics) *episodeTracer {
	network := model.TraceNetworkPod
	if info.IsExternal() || info.Labels[model.LabelHostNetwork] == "true" {
		network = model.TraceNetworkHost
	}
	node, addr := info.NodeName, info.PodIP
	base := func() model.TraceReport {
		return model.TraceReport{AgentVersion: config.Version, SourceNode: node, SourceAddress: addr, NetworkMode: network}
	}
	t := newEpisodeTracer(context.Background(), traceLimitsFrom(&cfg.Checkers.MTR), newTraceRing(), base)
	t.metrics = m
	// A peer may use a different network mode. Only the controller can
	// verify its node address, including for peers predating host_ip.
	t.peerAddress = func(p *checker.Target) string { return p.HostIP }
	return t
}

/*
observeTrace feeds the episode trigger with one peer result: a UDP burst's packets, an ICMP echo, a TCP
probe. Lost peers stay out: their traces were taken while they still failed as registered ones, and
every prober would otherwise re-trace a dead node for as long as it stays lost.
*/
func (s *Scheduler) observeTrace(peer *checker.Target, r *model.CheckResult) {
	s.mu.RLock()
	t := s.traces
	s.mu.RUnlock()
	if t == nil || peer.Lost || peer.External {
		return
	}
	tg := t.peerTarget(peer)
	switch r.Type {
	case model.CheckUDP:
		if d, ok := r.Details.(*model.UDPDetails); ok && d.PacketsSent > 0 {
			t.observePackets(tg, d.PacketsSent, d.PacketsSent-d.PacketsRecv)
		}
	case model.CheckICMP:
		lost := 0
		if !r.Success {
			lost = 1
		}
		t.observePackets(tg, 1, lost)
	case model.CheckTCP:
		t.observeTCP(tg, r.Success)
	case model.CheckPMTU, model.CheckDNS, model.CheckHTTP, model.CheckMTR, model.CheckExternal, model.CheckUplink:
		// MTR walks the path with small packets, which still cross a PMTU black hole; the rest are
		// not about a peer's path (uplink bursts arrive through observeUplinkTrace).
	}
}

// SetEpisodeTracer wires the episode trace trigger; its peer reports feed the mtr hop gauges.
func (s *Scheduler) SetEpisodeTracer(t *episodeTracer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.traces = t
	t.onReport = s.traceReported
}

// traceReported feeds kconmon_ng_mtr_hops and _hop_rtt_seconds from a peer's episode trace (Avg
// per hop), through the same delivery as a probe so a peer that left meanwhile writes nothing.
// Anchor traces have no destination node and stay out of these pair-labelled series.
func (s *Scheduler) traceReported(t traceTarget, rep *model.TraceReport) {
	if t.Kind != traceKindPeer {
		return
	}
	s.mu.RLock()
	gen := s.peerGen
	var peer *checker.Target
	for i := range s.peers {
		if s.peers[i].NodeName == t.Name {
			p := s.peers[i]
			peer = &p
			break
		}
	}
	s.mu.RUnlock()
	if peer == nil {
		return
	}
	res := traceCheckResult(rep)
	s.deliverPeer(&res, peer, gen)
}

// traceCheckResult is a report in the shape of an mtr result.
func traceCheckResult(rep *model.TraceReport) model.CheckResult {
	hops := make([]model.MTRHop, 0, len(rep.Hops))
	for i := range rep.Hops {
		h := &rep.Hops[i]
		hops = append(hops, model.MTRHop{
			Number: h.Number, IP: h.Address, RTT: h.Avg, LossRatio: h.LossRatio,
			Sent: h.Sent, Received: h.Received, Last: h.Last, Best: h.Best, Worst: h.Worst, StDev: h.StDev,
			Others: h.Others,
		})
	}
	return model.CheckResult{
		Type:      model.CheckMTR,
		Timestamp: rep.Start,
		Duration:  rep.End.Sub(rep.Start),
		Success:   rep.Reached,
		Details: &model.MTRDetails{
			Target: rep.Destination.Address, Hops: hops, Reached: rep.Reached,
			Mode: rep.Mode, Cycles: rep.Cycles, Size: rep.Size,
		},
	}
}

// errNoTracer refuses a trace task on an agent built without the episode tracer (tests).
var errNoTracer = errors.New("episode traces are not enabled on this agent")

// requestedTrace starts the reverse trace a TaskRequest asks for and answers at once whether it
// started; the report follows through ReportTrace.
func (e *TaskExecutor) requestedTrace(req *pb.TaskRequest) *pb.TaskResult {
	spec := req.GetTrace()
	if e.traces == nil {
		return e.errorResult(req, errNoTracer)
	}
	tg := traceTarget{Kind: traceKindPeer, Name: spec.GetDestinationName(), Address: spec.GetDestinationAddress()}
	why := model.TraceTrigger{Kind: traceKindReverse, Detail: "of " + spec.GetReverseOf(), At: time.Now().UTC()}
	refused := e.traces.startRequested(tg, why, int(spec.GetCycles()), int(spec.GetSize()), time.Duration(spec.GetIntervalNs()))
	if refused != refusedNone {
		return e.errorResult(req, fmt.Errorf("trace refused: %s", refused))
	}
	return &pb.TaskResult{
		TaskId:    req.GetTaskId(),
		AgentId:   e.source.AgentID,
		Success:   true,
		Timestamp: timestamppb.Now(),
	}
}

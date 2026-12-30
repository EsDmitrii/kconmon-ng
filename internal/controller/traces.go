package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// The leader's ring of episode traces (uplink card 4.4 point 2): 2000 reports or 8 MiB of their
// JSON, whichever is reached first; the oldest go.
const (
	traceStoreMaxReports = 2000
	traceStoreMaxBytes   = 8 << 20
	// traceReportMaxBytes bounds one report on the wire: 64 hops with 16 ECMP addresses each stay
	// far under it.
	traceReportMaxBytes = 256 << 10
	traceIDMaxLen       = 64
)

// Reverse trace (uplink card A.6): at most one per node per 15m, and a dispatch answers at once
// (the agent only says whether it started the trace).
const (
	reverseTraceCooldown   = 15 * time.Minute
	reverseDispatchTimeout = 30 * time.Second
	reverseMaxCandidates   = 3
)

type storedTrace struct {
	rep  model.TraceReport
	size int
}

// TraceStore is the leader's ring of episode traces, idempotent by report id. Safe for concurrent use.
type TraceStore struct {
	mu    sync.RWMutex
	order []storedTrace // oldest first
	ids   map[string]struct{}
	bytes int
}

func NewTraceStore() *TraceStore {
	return &TraceStore{ids: make(map[string]struct{})}
}

// Add keeps rep, whose JSON is size bytes, and reports whether it was new.
func (s *TraceStore) Add(rep *model.TraceReport, size int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ids[rep.ID]; ok {
		return false
	}
	s.order = append(s.order, storedTrace{rep: *rep, size: size})
	s.ids[rep.ID] = struct{}{}
	s.bytes += size
	for len(s.order) > 1 && (len(s.order) > traceStoreMaxReports || s.bytes > traceStoreMaxBytes) {
		old := s.order[0]
		s.order = s.order[1:]
		delete(s.ids, old.rep.ID)
		s.bytes -= old.size
	}
	return true
}

// List returns the reports of source node node (any when empty) to target (the destination's name
// or address, any when empty) that started at or after since, oldest first.
func (s *TraceStore) List(node, target string, since time.Time) []model.TraceReport {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.TraceReport, 0)
	for i := range s.order {
		rep := &s.order[i].rep
		if node != "" && rep.SourceNode != node {
			continue
		}
		if target != "" && rep.Destination.Name != target && rep.Destination.Address != target {
			continue
		}
		if !since.IsZero() && rep.Start.Before(since) {
			continue
		}
		out = append(out, *rep)
	}
	return out
}

// Get returns the report with id.
func (s *TraceStore) Get(id string) (model.TraceReport, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.order {
		if s.order[i].rep.ID == id {
			return s.order[i].rep, true
		}
	}
	return model.TraceReport{}, false
}

// Len is how many reports the store holds.
func (s *TraceStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.order)
}

// traceState is the GRPCServer's episode-trace half, built on first use so the constructor and its
// callers stay as they are.
type traceState struct {
	store   *TraceStore
	reverse *reverseTracer
}

func (s *GRPCServer) traces() *traceState {
	s.traceOnce.Do(func() {
		s.traceSt = &traceState{
			store: NewTraceStore(),
			reverse: &reverseTracer{
				now:    time.Now,
				last:   make(map[string]time.Time),
				agents: s.registry.GetAll,
				nodeAddress: func(node string) string {
					a, ok := s.registry.GetByNodeName(node)
					if !ok {
						return ""
					}
					return s.traceAddress(&a)
				},
				segmentOf: func(node string) string {
					if a, ok := s.registry.GetByNodeName(node); ok {
						return a.UplinkGateway
					}
					return ""
				},
				dispatch: s.taskMgr.Dispatch,
				spawn:    func(f func()) { go f() },
			},
		}
	})
	return s.traceSt
}

// TraceStore is the leader's ring the traces API serves.
func (s *GRPCServer) TraceStore() *TraceStore { return s.traces().store }

/*
ReportTrace takes one episode trace from an agent (uplink card 4.4). Leader-only, like Deregister:
the ACK is the promise the report is on record. The caller must be the registered agent, from where
it registered (heartbeatFromItsAgent), and the report must be its own node's: an agent reports only
its own node's traces. A report the store already holds is ACKed again and changes nothing, so an
agent may re-send its ring after every reconnect. A new one is announced as trace.completed, and a
gateway- or anchor-triggered one asks another segment for the reverse trace.
*/
func (s *GRPCServer) ReportTrace(ctx context.Context, req *pb.TraceReportRequest) (*emptypb.Empty, error) {
	if s.gate.lost() {
		return nil, errNotLeader
	}
	id := req.GetAgentId()
	if err := checkAgentID(id); err != nil {
		return nil, err
	}
	raw := req.GetReportJson()
	if len(raw) == 0 || len(raw) > traceReportMaxBytes {
		return nil, status.Errorf(codes.InvalidArgument, "trace report of %d bytes, want 1..%d", len(raw), traceReportMaxBytes)
	}
	var rep model.TraceReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "trace report: %v", err)
	}
	if err := validateTraceReport(&rep); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	a, ok := s.registry.Get(id)
	if !ok || !s.heartbeatFromItsAgent(ctx, id) {
		return nil, status.Errorf(codes.NotFound, "agent %s not registered", id)
	}
	if rep.SourceNode != a.NodeName {
		slog.Warn("trace refused: an agent reported another node's trace",
			"id", id, "node", a.NodeName, "reportNode", rep.SourceNode, "caller", callerString(ctx))
		return nil, status.Errorf(codes.PermissionDenied, "agent of node %q reported a trace of node %q", a.NodeName, rep.SourceNode)
	}
	st := s.traces()
	if !st.store.Add(&rep, len(raw)) {
		return &emptypb.Empty{}, nil
	}
	s.PublishEvent(&pb.Event{Payload: &pb.Event_TraceCompleted{TraceCompleted: &pb.TraceCompleted{
		Id:                 rep.ID,
		SourceNode:         rep.SourceNode,
		DestinationKind:    rep.Destination.Kind,
		DestinationName:    rep.Destination.Name,
		DestinationAddress: rep.Destination.Address,
		ReportJson:         raw,
	}}})
	st.reverse.consider(&rep)
	return &emptypb.Empty{}, nil
}

func validateTraceReport(rep *model.TraceReport) error {
	switch {
	case rep.ID == "" || len(rep.ID) > traceIDMaxLen:
		return fmt.Errorf("trace report id %q: want 1..%d characters", rep.ID, traceIDMaxLen)
	case strings.ContainsAny(rep.ID, "/?#% \t\n"):
		return fmt.Errorf("trace report id %q: no separators", rep.ID)
	case rep.SourceNode == "":
		return errors.New("trace report without a source node")
	case len(rep.Hops) > trace.MaxHops:
		return fmt.Errorf("trace report with %d hops, at most %d", len(rep.Hops), trace.MaxHops)
	}
	return nil
}

// traceAddress prefers the advertised host IP only when Node status
// confirms it. Older agents lack host_ip. No Node evidence means no
// automatic probe, without affecting ordinary peer traffic.
func (s *GRPCServer) traceAddress(a *model.AgentInfo) string {
	if a.IsExternal() {
		return ""
	}
	first := ""
	for _, raw := range s.addressesOfNode(a.NodeName) {
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Zone() != "" || !ip.Unmap().IsGlobalUnicast() {
			continue
		}
		addr := ip.Unmap().String()
		if addr == a.HostIP {
			return addr
		}
		if first == "" {
			first = addr
		}
	}
	return first
}

/*
reverseTracer is uplink card A.6: with clean pairs no peer sees the loss toward a node, so the inbound
trace a provider asks for would never be taken. When a gateway- or anchor-triggered report arrives,
the leader asks an agent on another node (in another segment once segments are known) for a trace
toward the reporting node's address, with the report's size and cycles, at most once per node per
15m. The agent applies its own per-target cooldown and limits and answers at once; a refusal stamps
nothing here and the next candidate is asked.
*/
type reverseTracer struct {
	mu          sync.Mutex
	now         func() time.Time
	last        map[string]time.Time
	agents      func() []model.AgentInfo
	nodeAddress func(node string) string
	// segmentOf names a node's segment (its uplink gateway); nil or "" is unknown, and an unknown
	// segment counts as another one.
	segmentOf func(node string) string
	dispatch  func(ctx context.Context, agentID string, req *pb.TaskRequest) (*pb.TaskResult, error)
	spawn     func(func())
}

func (r *reverseTracer) consider(rep *model.TraceReport) {
	if rep.Trigger.Kind != "gateway" && rep.Trigger.Kind != "anchor" {
		return
	}
	if !trace.ValidReverseShape(rep.Cycles, rep.Size, rep.Interval) {
		return
	}
	node := rep.SourceNode
	now := r.now()
	r.mu.Lock()
	if last, ok := r.last[node]; ok && now.Sub(last) < reverseTraceCooldown {
		r.mu.Unlock()
		return
	}
	// Stamped before the dispatch so a second report of the same episode does not race it.
	r.last[node] = now
	r.mu.Unlock()

	addr := r.nodeAddress(node)
	candidates := r.candidates(node)
	if addr == "" || len(candidates) == 0 {
		slog.Info("no reverse trace: no node address or no agent in another segment", "node", node, "report", rep.ID)
		r.unstamp(node, now)
		return
	}
	spec := &pb.TraceSpec{
		DestinationAddress: addr,
		DestinationName:    node,
		Cycles:             uint32(max(rep.Cycles, 0)), //nolint:gosec // checked by ValidReverseShape
		Size:               uint32(max(rep.Size, 0)),   //nolint:gosec // checked by ValidReverseShape
		IntervalNs:         int64(rep.Interval),
		ReverseOf:          rep.ID,
	}
	r.spawn(func() {
		for i := range candidates {
			if r.ask(&candidates[i], spec) {
				return
			}
		}
		r.unstamp(node, now)
	})
}

func (r *reverseTracer) unstamp(node string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last[node].Equal(at) {
		delete(r.last, node)
	}
}

// candidates are agents on other nodes, outside node's segment when segments are known, in node
// name order so the choice is stable.
func (r *reverseTracer) candidates(node string) []model.AgentInfo {
	seg := ""
	if r.segmentOf != nil {
		seg = r.segmentOf(node)
	}
	var out []model.AgentInfo
	agents := r.agents()
	for i := range agents {
		a := &agents[i]
		if a.NodeName == node || a.IsExternal() || a.Lost {
			continue
		}
		if seg != "" && r.segmentOf(a.NodeName) == seg {
			continue
		}
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeName < out[j].NodeName })
	if len(out) > reverseMaxCandidates {
		out = out[:reverseMaxCandidates]
	}
	return out
}

func (r *reverseTracer) ask(a *model.AgentInfo, spec *pb.TraceSpec) bool {
	ctx, cancel := context.WithTimeout(context.Background(), reverseDispatchTimeout)
	defer cancel()
	res, err := r.dispatch(ctx, a.ID, &pb.TaskRequest{
		TaskId:    uuid.NewString(),
		CheckType: string(model.CheckMTR),
		Trace:     spec,
	})
	switch {
	case err != nil:
		slog.Info("reverse trace not dispatched", "agent", a.ID, "toward", spec.GetDestinationName(), "error", err)
		return false
	case !res.GetSuccess():
		slog.Info("reverse trace refused", "agent", a.ID, "toward", spec.GetDestinationName(), "reason", res.GetError())
		return false
	}
	slog.Info("reverse trace started", "agent", a.ID, "from", a.NodeName, "toward", spec.GetDestinationName(),
		"reverseOf", spec.GetReverseOf())
	return true
}

// TracesHandler serves the leader's ring: GET /api/v1/traces?node=&target=&since= (JSON) and
// GET /api/v1/traces/<id>[?format=text].
type TracesHandler struct {
	store *TraceStore
}

func NewTracesHandler(store *TraceStore) *TracesHandler {
	return &TracesHandler{store: store}
}

// TraceList is the body of GET /api/v1/traces.
type TraceList struct {
	Traces []model.TraceReport `json:"traces"`
}

func (h *TracesHandler) serveList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var since time.Time
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			http.Error(w, "since: want an RFC 3339 time", http.StatusBadRequest)
			return
		}
		since = t
	}
	writeJSONBody(w, TraceList{Traces: h.store.List(q.Get("node"), q.Get("target"), since)})
}

func (h *TracesHandler) serveOne(w http.ResponseWriter, r *http.Request) {
	rep, ok := h.store.Get(r.PathValue("id"))
	if !ok {
		http.Error(w, "trace not found", http.StatusNotFound)
		return
	}
	switch r.URL.Query().Get("format") {
	case "", "json":
		writeJSONBody(w, rep)
	case "text":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(trace.Text(&rep)))
	default:
		http.Error(w, "format: want json or text", http.StatusBadRequest)
	}
}

func writeJSONBody(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("writing a traces response", "error", err)
	}
}

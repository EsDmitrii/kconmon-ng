package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/google/uuid"
)

const (
	defaultDiagnosticsTimeout = 60 * time.Second
	maxDiagnosticsTimeout     = 120 * time.Second

	// diagnosticsWriteGrace is the slack this handler adds on top of the negotiated dispatch timeout
	// when it arms the connection's write deadline. The dispatch may return at the very last moment
	// of its budget, and the response still has to be marshalled and pushed onto the wire after
	// that; the grace is that tail, not extra dispatch time.
	diagnosticsWriteGrace = 10 * time.Second

	// maxDiagnosticsBodyBytes bounds the request body: a handful of names and one address.
	maxDiagnosticsBodyBytes = 64 << 10
)

const (
	// destinationKindNode resolves Destination against the agent registry; it is the default and the
	// only kind that existed.
	destinationKindNode = "node"
	// destinationKindExternal skips the registry: DestinationAddress carries the
	// address to probe and Destination, if present, only names it.
	destinationKindExternal = "external"

	// capabilityExternalChecks is the AgentMeta.capabilities flag an agent build advertises when it
	// can probe a destination that is not a registered agent; a pre-M4 agent advertises nothing and
	// ignores TaskRequest.external_target silently.
	capabilityExternalChecks = "external-checks"

	// externalTargetKindHost is the ExternalTarget.kind this endpoint produces.
	// The HTTP body carries only an address, and an address without a scheme is
	// a host; "url" targets arrive with the operator-defined target objects.
	externalTargetKindHost = "host"
	// externalTargetDefaultPort is ExternalTarget.port's "use the check type's
	// own default" sentinel: the HTTP body has no port field yet.
	externalTargetDefaultPort = 0
)

// podPlane is the only network plane agents probe. They never read TaskRequest.plane, so a request
// for any other plane would run a pod probe and publish it under that plane's name.
const podPlane = "pod"

// validCheckTypes is the set of diagnostic check types the API accepts.
var validCheckTypes = map[string]struct{}{
	string(model.CheckTCP):  {},
	string(model.CheckUDP):  {},
	string(model.CheckICMP): {},
	string(model.CheckPMTU): {},
	string(model.CheckDNS):  {},
	string(model.CheckHTTP): {},
	string(model.CheckMTR):  {},
}

/*
externalCapableDiagnosticTypes mirrors the agent's externalCapableChecks (internal/agent/tasks.go):
the only types it runs against a destination that is not another agent. The agent refuses the rest
with success=false, which the caller would read as a failed probe, so they are a 400 here.
*/
var externalCapableDiagnosticTypes = map[string]struct{}{
	string(model.CheckTCP):  {},
	string(model.CheckICMP): {},
	string(model.CheckMTR):  {},
}

// TaskDispatcher dispatches a diagnostic task to an agent and waits for the
// result. Implemented by *TaskManager; kept as an interface so the handler can
// be tested without a live gRPC stream.
type TaskDispatcher interface {
	Dispatch(ctx context.Context, agentID string, req *pb.TaskRequest) (*pb.TaskResult, error)
}

// diagnosticsRequest is the POST /api/v1/diagnostics body.
type diagnosticsRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Type        string `json:"type"`
	Plane       string `json:"plane"`
	// DestinationKind is "node" or "external".
	DestinationKind    string `json:"destinationKind,omitempty"`
	DestinationAddress string `json:"destinationAddress,omitempty"`
	// Cycles is how many cycles an mtr runs; 0 is the agent's default of 10 (uplink card 4.3).
	Cycles int `json:"cycles,omitempty"`
}

// On-demand mtr cycles: 100 at most, so the longest trace (about 103s, see below) fits the 120s
// dispatch timeout. A cycle is one interval (1s), and the last probe waits up to 2s more, so a run of
// n cycles needs about n+3 seconds of the dispatch timeout.
const (
	maxOnDemandMTRCycles = 100
	onDemandMTRCycle     = time.Second
	onDemandMTRSlack     = 3 * time.Second
)

// EventPublisher is the seam DiagnosticsHandler uses to emit domain events for
// each on-demand diagnostic dispatch. Satisfied by *GRPCServer.
type EventPublisher interface {
	PublishEvent(ev *pb.Event)
}

// DiagnosticsHandler serves POST /api/v1/diagnostics: it resolves the source
// and destination nodes to registered agents, dispatches an on-demand task to
// the source agent, and returns the resulting model.CheckResult verbatim.
type DiagnosticsHandler struct {
	registry   *Registry
	dispatcher TaskDispatcher
	metrics    *metrics.PrometheusMetrics
	gate       leaderGate
	events     EventPublisher
	// now is the clock the write deadline is computed against; overridden in tests.
	now func() time.Time
}

func NewDiagnosticsHandler(
	registry *Registry,
	dispatcher TaskDispatcher,
	m *metrics.PrometheusMetrics,
	leaderElection bool,
	isLeader func() bool,
	events EventPublisher,
) *DiagnosticsHandler {
	return &DiagnosticsHandler{
		registry:   registry,
		dispatcher: dispatcher,
		metrics:    m,
		gate:       leaderGate{enabled: leaderElection, isLeader: isLeader},
		events:     events,
		now:        time.Now,
	}
}

func (h *DiagnosticsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Only the leader holds an authoritative view of registered agents and
	// their streams; non-leaders cannot dispatch.
	if h.gate.refuse(w) {
		return
	}

	var req diagnosticsRequest
	if !decodeJSONBody(w, r, maxDiagnosticsBodyBytes, &req) {
		return
	}

	destKind := req.DestinationKind
	if destKind == "" {
		destKind = destinationKindNode
	}
	switch destKind {
	case destinationKindNode, destinationKindExternal:
	default:
		http.Error(w, "destinationKind must be node or external", http.StatusBadRequest)
		return
	}

	// A node destination is named; an external one is addressed. Either way
	// something must identify the far end, so both fields empty is a 400.
	if req.Source == "" || req.Type == "" || (destKind == destinationKindNode && req.Destination == "") {
		http.Error(w, "source, destination and type are required", http.StatusBadRequest)
		return
	}
	if destKind == destinationKindExternal && req.DestinationAddress == "" {
		http.Error(w, "destinationAddress is required when destinationKind is external", http.StatusBadRequest)
		return
	}
	if _, ok := validCheckTypes[req.Type]; !ok {
		http.Error(w, "invalid check type", http.StatusBadRequest)
		return
	}
	if req.Type == string(model.CheckPMTU) && destKind == destinationKindExternal {
		http.Error(w, "pmtu probes another agent's echo listener; destinationKind must be node", http.StatusBadRequest)
		return
	}
	if _, ok := externalCapableDiagnosticTypes[req.Type]; !ok && destKind == destinationKindExternal {
		reason := req.Type + " is not a one-off external check; use destinationKind node, " +
			"or a continuous external check for an external resolver or URL"
		if req.Type == string(model.CheckUDP) {
			reason = "udp counts replies from the kconmon probe server, which only another agent runs, " +
				"so destinationKind must be node"
		}
		http.Error(w, "external destinations support tcp, icmp and mtr checks only; "+reason, http.StatusBadRequest)
		return
	}

	if req.Cycles != 0 && req.Type != string(model.CheckMTR) {
		http.Error(w, "cycles applies to mtr only", http.StatusBadRequest)
		return
	}
	if req.Cycles < 0 || req.Cycles > maxOnDemandMTRCycles {
		http.Error(w, fmt.Sprintf("cycles must be 1..%d", maxOnDemandMTRCycles), http.StatusBadRequest)
		return
	}

	if req.Plane != "" && req.Plane != podPlane {
		http.Error(w, `plane must be "pod": agents probe the pod network only`, http.StatusBadRequest)
		return
	}

	source, ok := h.registry.GetByNodeName(req.Source)
	if !ok {
		h.count(req.Type, "not_found")
		http.Error(w, "no agent registered on source node", http.StatusNotFound)
		return
	}
	// An agent that lists its planes without this type would refuse the task with success=false, which
	// a caller reads as a failed probe; answer 501 instead, like the external-checks gate below. External
	// destinations are probed by the same checker, so the gate applies to them too.
	if !advertisesPlane(source.Capabilities, req.Type) {
		h.count(req.Type, "unsupported")
		http.Error(w,
			"agent on node "+source.NodeName+" does not run "+req.Type+" probes ("+planeGateReason(req.Type)+")",
			http.StatusNotImplemented)
		return
	}

	// Stamp the task ID here rather than letting Dispatch mint it, so the
	// dispatch-start event published below carries the same ID as the terminal
	// event and a Console can correlate the two halves of one run.
	task := &pb.TaskRequest{
		TaskId:    uuid.NewString(),
		CheckType: req.Type,
		Plane:     podPlane,
	}

	// destName is what every published event reports as destination_node; the address never appears —
	// name is the only external field allowed to become an identifier downstream.
	destName := req.Destination

	if destKind == destinationKindExternal {
		// Gate on the SOURCE agent: it is the one that has to understand
		// external_target. Answering 501 here beats a mystifying timeout from an
		// old agent that ignored the field.
		if !slices.Contains(source.Capabilities, capabilityExternalChecks) {
			h.count(req.Type, "unsupported")
			http.Error(w,
				"agent on node "+source.NodeName+" does not support external destinations",
				http.StatusNotImplemented)
			return
		}
		if destName == "" {
			destName = req.DestinationAddress
		}
		// Exactly one of Target/ExternalTarget is ever populated: the agent
		// treats both-set as malformed.
		task.ExternalTarget = &pb.ExternalTarget{
			Name:    destName,
			Kind:    externalTargetKindHost,
			Address: req.DestinationAddress,
			Port:    externalTargetDefaultPort,
		}
	} else {
		destination, found := h.registry.GetByNodeName(req.Destination)
		if !found {
			h.count(req.Type, "not_found")
			http.Error(w, "no agent registered on destination node", http.StatusNotFound)
			return
		}
		task.Target = agentInfoToProto(destination)
	}

	timeout := h.resolveTimeout(r)
	if req.Cycles > 0 {
		// A trace that outlives the dispatch timeout is lost: the caller gets a 504 and the agent's
		// answer arrives at nobody. Refuse it up front and say what would fit.
		if need := time.Duration(req.Cycles)*onDemandMTRCycle + onDemandMTRSlack; need > timeout {
			http.Error(w, fmt.Sprintf("%d mtr cycles take about %ds, more than the %ds timeout; "+
				"ask with ?timeout= (at most %ds) or for fewer cycles",
				req.Cycles, int(need/time.Second), int(timeout/time.Second), int(maxDiagnosticsTimeout/time.Second)),
				http.StatusBadRequest)
			return
		}
		task.MtrCycles = uint32(req.Cycles) //nolint:gosec // bounded to 1..maxOnDemandMTRCycles above
	}
	// The connection's write deadline was armed with the server-wide controllerHTTPWriteTimeout when
	// this request was read, and that budget is sized for endpoints answering in milliseconds. This
	// one waits for a real probe -- an MTR trace with 30 silent TTLs takes ~30s -- so it must own the
	// deadline for the response it negotiated, or a finished trace is written into a dead socket and
	// the caller sees nothing but EOF.
	h.extendWriteDeadline(w, timeout)

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	h.publishDispatched(task.GetTaskId(), req.Type, req.Source, destName)

	res, err := h.dispatcher.Dispatch(ctx, source.ID, task)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			h.count(req.Type, "timeout")
			h.publishProgress(task.GetTaskId(), req.Type, req.Source, destName, "timeout")
			http.Error(w, "diagnostics dispatch timed out", http.StatusGatewayTimeout)
		case errors.Is(err, context.Canceled):
			// The caller went away (Ctrl-C, a cancelled Console run): nothing failed and nobody reads a reply.
			h.count(req.Type, "cancelled")
		case errors.Is(err, ErrAgentNotSubscribed):
			// The source agent is registered but has no active task stream, so
			// there is no agent able to run the check.
			h.count(req.Type, "not_found")
			h.publishProgress(task.GetTaskId(), req.Type, req.Source, destName, "error")
			http.Error(w, "source agent has no active diagnostics stream", http.StatusNotFound)
		case errors.Is(err, ErrLeadershipLost):
			// Demoted while the task was in flight: the caller retries against the new leader, as it
			// does for a standby's "not the leader".
			h.count(req.Type, "error")
			h.publishProgress(task.GetTaskId(), req.Type, req.Source, destName, "error")
			http.Error(w, "leadership lost", http.StatusServiceUnavailable)
		default:
			h.count(req.Type, "error")
			h.publishProgress(task.GetTaskId(), req.Type, req.Source, destName, "error")
			http.Error(w, "diagnostics dispatch failed", http.StatusBadGateway)
		}
		return
	}

	body := diagnosticsBody(res, req.Type, req.Source, destName, h.now())
	h.publishObserved(task.GetTaskId(), req.Type, req.Source, destName, body)
	w.Header().Set("Content-Type", "application/json")
	// nosniff pins the declared JSON type so no browser will ever interpret
	// this response as HTML, closing the theoretical XSS vector gosec's taint
	// analysis flags for echoing agent-produced bytes.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := h.deliver(w, body); err != nil {
		// The check RAN. Nothing downstream will ever see it: the Console records an MTR snapshot
		// from this response body and from nothing else, and there is no store on this side to park
		// it in. Say so loudly rather than let a completed trace disappear.
		h.count(req.Type, "undelivered")
		h.publishProgress(task.GetTaskId(), req.Type, req.Source, destName, "undelivered")
		slog.Error("diagnostic completed but its result could not be delivered to the caller",
			"taskId", task.GetTaskId(), "checkType", req.Type, "source", req.Source,
			"destination", destName, "timeout", timeout, "error", err)
		return
	}
	h.count(req.Type, "ok")
}

// extendWriteDeadline gives the response the same budget the dispatch negotiated, plus the tail
// needed to write it. A ResponseWriter that cannot carry a deadline (httptest's recorder, a
// middleware that does not unwrap) is not an error: there is no connection to bound.
func (h *DiagnosticsHandler) extendWriteDeadline(w http.ResponseWriter, timeout time.Duration) {
	err := http.NewResponseController(w).SetWriteDeadline(h.now().Add(timeout + diagnosticsWriteGrace))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		slog.Warn("could not extend the diagnostics write deadline; a slow dispatch may be cut short",
			"timeout", timeout, "error", err)
	}
}

// deliver writes body and forces it onto the wire, so a response the connection never accepted is an
// error here instead of a silent loss: without the flush the bytes sit in net/http's buffer and the
// write error surfaces after this handler has already returned, where nobody reads it.
func (h *DiagnosticsHandler) deliver(w http.ResponseWriter, body []byte) error {
	if _, err := w.Write(body); err != nil { //nolint:gosec // G705: JSON response with nosniff, never rendered as HTML
		return err
	}
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

/*
diagnosticsBody returns the bytes a successful dispatch answers with and publishes its terminal event
from: the agent's serialized model.CheckResult, verbatim, so the CLI sees exactly what the agent
produced. An agent that reported no payload gets one built from the task instead; an empty 200 reads
as "unexpected end of JSON input" to every JSON client, and the event would never be published.
*/
func diagnosticsBody(res *pb.TaskResult, checkType, source, destination string, now time.Time) []byte {
	if len(res.GetDetailsJson()) > 0 {
		return res.GetDetailsJson()
	}
	ts := now
	if res.GetTimestamp() != nil {
		ts = res.GetTimestamp().AsTime()
	}
	body, err := json.Marshal(model.CheckResult{
		Type:        model.CheckType(checkType),
		Success:     res.GetSuccess(),
		Source:      source,
		Destination: destination,
		Error:       res.GetError(),
		Timestamp:   ts,
	})
	if err != nil {
		return []byte(`{"success":false,"error":"agent reported no result payload"}`)
	}
	return body
}

// advertisesPlane reports whether caps allow a task of this type. An agent advertising no plane:* at all
// predates plane capabilities and is read as "all planes" (model.CapabilityPlanePrefix).
func advertisesPlane(caps []string, checkType string) bool {
	listed := false
	for _, c := range caps {
		if c == model.CapabilityPlanePrefix+checkType {
			return true
		}
		if strings.HasPrefix(c, model.CapabilityPlanePrefix) {
			listed = true
		}
	}
	return !listed
}

// planeGateReason says why an agent that lists its planes can leave checkType out.
func planeGateReason(checkType string) string {
	switch checkType {
	case string(model.CheckPMTU):
		return "older than 2.5.0, checkers.pmtu.enabled=false, or an OS without pmtu support"
	case string(model.CheckMTR):
		return "the agent does not advertise plane:mtr"
	default:
		return "checkers." + checkType + ".enabled=false"
	}
}

// resolveTimeout returns the dispatch timeout: the ?timeout= query value in
// seconds, defaulting to 60s and capped at 120s. Invalid values fall back to
// the default.
func (h *DiagnosticsHandler) resolveTimeout(r *http.Request) time.Duration {
	raw := r.URL.Query().Get("timeout")
	if raw == "" {
		return defaultDiagnosticsTimeout
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return defaultDiagnosticsTimeout
	}
	// Clamp in seconds before multiplying: past ~9.2e9 seconds time.Duration overflows to a negative
	// value that would slip under the cap.
	if int64(secs) > int64(maxDiagnosticsTimeout/time.Second) {
		return maxDiagnosticsTimeout
	}
	return time.Duration(secs) * time.Second
}

func (h *DiagnosticsHandler) count(checkType, result string) {
	h.metrics.ControllerDiagnostics.WithLabelValues(checkType, result).Inc()
}

// publishDispatched announces that a diagnostic was handed to the source agent.
// mtr gets its own MTRTriggered event instead of a generic progress update.
func (h *DiagnosticsHandler) publishDispatched(taskID, checkType, source, destination string) {
	if h.events == nil {
		return
	}
	if checkType == string(model.CheckMTR) {
		h.events.PublishEvent(&pb.Event{Payload: &pb.Event_MtrTriggered{
			MtrTriggered: &pb.MTRTriggered{TaskId: taskID, SourceNode: source, DestinationNode: destination},
		}})
		return
	}
	h.publishProgress(taskID, checkType, source, destination, "dispatched")
}

func (h *DiagnosticsHandler) publishProgress(taskID, checkType, source, destination, state string) {
	if h.events == nil {
		return
	}
	h.events.PublishEvent(&pb.Event{Payload: &pb.Event_DiagnosticProgress{
		DiagnosticProgress: &pb.DiagnosticProgress{
			TaskId: taskID, CheckType: checkType, SourceNode: source, DestinationNode: destination, State: state,
		},
	}})
}

// publishObserved decodes the agent's CheckResult and emits either a CheckObserved (non-mtr types)
// or an MTRCompleted (mtr, with hops).
func (h *DiagnosticsHandler) publishObserved(taskID, checkType, source, destination string, body []byte) {
	if h.events == nil {
		return
	}

	if checkType == string(model.CheckMTR) {
		// The outer Details is shallower than the embedded CheckResult's, so it takes the field.
		var trace struct {
			model.CheckResult
			Details model.MTRDetails `json:"details"`
		}
		if err := json.Unmarshal(body, &trace); err != nil {
			slog.Warn("failed to decode CheckResult for event publishing", "error", err, "taskId", taskID)
			return
		}
		h.events.PublishEvent(&pb.Event{Payload: &pb.Event_MtrCompleted{
			MtrCompleted: &pb.MTRCompleted{
				TaskId: taskID, SourceNode: source, DestinationNode: destination,
				Success: trace.Success, Error: trace.Error, Hops: mtrHopsToProto(trace.Details.Hops),
			},
		}})
		return
	}

	var result model.CheckResult
	if err := json.Unmarshal(body, &result); err != nil {
		slog.Warn("failed to decode CheckResult for event publishing", "error", err, "taskId", taskID)
		return
	}
	h.events.PublishEvent(&pb.Event{Payload: &pb.Event_CheckObserved{
		CheckObserved: &pb.CheckObserved{
			TaskId: taskID, CheckType: checkType, SourceNode: source, DestinationNode: destination, Plane: podPlane,
			Success: result.Success, DurationNs: result.Duration.Nanoseconds(), Error: result.Error,
		},
	}})
}

func mtrHopsToProto(hops []model.MTRHop) []*pb.MTRHop {
	out := make([]*pb.MTRHop, 0, len(hops))
	for i := range hops {
		out = append(out, &pb.MTRHop{
			Number:    int32(hops[i].Number), //nolint:gosec // G115: a hop number is a TTL, at most 255
			Ip:        hops[i].IP,
			Hostname:  hops[i].Hostname,
			RttNs:     hops[i].RTT.Nanoseconds(),
			LossRatio: hops[i].LossRatio,
		})
	}
	return out
}

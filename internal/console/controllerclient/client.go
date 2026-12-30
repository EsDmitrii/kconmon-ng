// Package controllerclient is the Console's HTTP client for the controller's
// in-cluster API (topology snapshot, version/capability probe). A non-leader
// controller replica returns 503; the client retries with backoff.
package controllerclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// ErrUnavailable is returned when the controller kept answering 503
// (no leader reachable) after all retries.
var ErrUnavailable = errors.New("controller unavailable")

// Diagnose's sentinel errors, one per plain-text http.Error status the controller's POST
// /api/v1/diagnostics returns (internal/controller/diagnostics.go).
var (
	ErrNoAgent      = errors.New("no agent on node")   // controller 404
	ErrDispatch     = errors.New("dispatch failed")    // controller 502
	ErrCheckTimeout = errors.New("dispatch timed out") // controller 504
	ErrBadRequest   = errors.New("invalid request")    // controller 400
	// ErrExternalUnsupported is the controller's 501: the SOURCE agent does not run this check,
	// either the check type (not among its advertised planes) or an external destination (no
	// "external-checks" capability). The name predates the check-type case.
	ErrExternalUnsupported = errors.New("source agent does not run this check") // controller 501
	// ErrResultLost is the failure with no status at all: the controller accepted the POST and then
	// closed the connection without writing a response. The check itself may well have SUCCEEDED on
	// the agent -- what failed is the delivery -- so this is deliberately not ErrCheckTimeout, and
	// deliberately not retried: the probe already ran, and re-running a multi-minute trace to chase
	// a transport fault would cost the same minutes again.
	ErrResultLost = errors.New("controller closed the connection before answering")
)

const (
	// Each 503 retry goes out on a fresh connection, so an attempt is an independent draw among the
	// controller replicas: missing the leader R-1 times out of R has probability ((R-1)/R)^N.
	maxAttempts = 6
	// A 503 means "wrong replica", not "overloaded", so the wait only has to outlast the redial.
	initialBackoff  = 200 * time.Millisecond
	maxRetryBackoff = time.Second
	// A standby's "not the leader" proves the leader is up behind the same Service, so that answer
	// gets more, shorter draws: six missed a two-replica leader 1 time in 64, which failed about 1.5%
	// of run pairs on a healthy fleet; twenty miss it about once in a million, in about the same
	// 3.5 s the six took.
	maxStandbyAttempts  = 20
	standbyBackoff      = 50 * time.Millisecond
	maxStandbyBackoff   = 200 * time.Millisecond
	standbyAnswer       = "not the leader" // internal/controller.notLeaderMsg
	maxErrorPrefixBytes = 512
	maxBodyBytes        = 4 << 20 // topology snapshots are small; 4 MiB is generous

	// diagnosticsTimeoutCap mirrors internal/controller/diagnostics.go's maxDiagnosticsTimeout; the
	// controller silently clamps ?timeout= server-side.
	diagnosticsTimeoutCap = 120 * time.Second

	// diagnoseCtxSlack is added on top of the per-request timeout sent to the controller (?timeout=)
	// when bounding tryDiagnose's own context.
	diagnoseCtxSlack = 10 * time.Second
)

// Node mirrors docs/api.md GET /api/v1/topology "nodes" entries.
type Node struct {
	Name  string `json:"name"`
	Zone  string `json:"zone"`
	Ready bool   `json:"ready"`
}

// Agent mirrors docs/api.md GET /api/v1/topology "agents" entries.
type Agent struct {
	ID       string `json:"id"`
	NodeName string `json:"nodeName"`
	PodIP    string `json:"podIP"`
	Zone     string `json:"zone"`
	// Labels and Capabilities are the agent's own registration data, carried verbatim: the web
	// derives "external" (kconmon-ng.io/external) and the probed planes (plane:*) from them, and
	// a struct without the fields silently dropped both on re-marshal. Absent (nil, omitted) means
	// the agent sent none, which consumers must read as "unknown", never as "unsupported".
	Labels       map[string]string `json:"labels,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
}

// Topology is the controller's topology snapshot.
type Topology struct {
	Nodes     []Node    `json:"nodes"`
	Agents    []Agent   `json:"agents"`
	Timestamp time.Time `json:"timestamp"`
	// ProbePlan is present only while the controller runs a sparse topology plan: source node name
	// to the sorted node names it is planned to probe. Absent — nil, and omitted on re-marshal —
	// means full mesh (or a controller that predates the field), and the matrix must then treat
	// every pair as intended. Decoded here so the proxy and the websocket pusher, which both
	// re-marshal this struct, do not silently drop it.
	ProbePlan map[string][]string `json:"probePlan,omitempty"`
}

// Version is the controller's build identity, used for capability detection.
type Version struct {
	Version      string   `json:"version"`
	Commit       string   `json:"commit"`
	Capabilities []string `json:"capabilities"`
	/* The CIDRs the fleet's agents will actually probe. Empty when the external checker is off, or
	   when the controller predates the field — in both cases the Console cannot claim a target is
	   unreachable, so it says nothing rather than guessing. */
	ExternalAllowedCIDRs []string `json:"externalAllowedCidrs"`
}

// HasCapability reports whether name is present in Capabilities. Safe to call
// on a nil Capabilities slice (a controller that predates capability flags) —
// always returns false in that case.
func (v *Version) HasCapability(name string) bool {
	return slices.Contains(v.Capabilities, name)
}

// Client talks to one controller Service base URL.
type Client struct {
	base   string
	hc     *http.Client
	diagHC *http.Client
	// tr is the transport both clients share, owned by this Client so dropping its pooled
	// connections cannot disturb anything else in the process.
	tr *http.Transport
	// retryHC and retryDiagHC carry every retry after a 503 on a connection of its own: with a pool,
	// a concurrent request can hand back a connection pinned to the standby between redial and the
	// retry, and the retry is no new draw at all.
	retryHC     *http.Client
	retryDiagHC *http.Client
}

// clientsFor returns the hc/diagHC pair for an attempt: pooled first, fresh connections after.
func (c *Client) clientsFor(attempt int) (hc, diagHC *http.Client) {
	if attempt > 1 {
		return c.retryHC, c.retryDiagHC
	}
	return c.hc, c.diagHC
}

// retryLadder is the 503 retry state the three calls share.
type retryLadder struct {
	attempt int
	backoff time.Duration
	standby time.Duration
}

func newRetryLadder() *retryLadder {
	return &retryLadder{attempt: 1, backoff: initialBackoff, standby: standbyBackoff}
}

// again reports whether the 503 answer body earns another attempt, and waits for it; false with a
// nil error means the budget is spent.
func (l *retryLadder) again(ctx context.Context, c *Client, body []byte) (bool, error) {
	isStandby := string(bytes.TrimSpace(body)) == standbyAnswer
	limit := maxAttempts
	if isStandby {
		limit = maxStandbyAttempts
	}
	if l.attempt >= limit {
		return false, nil
	}
	c.redial()
	wait := l.backoff
	if isStandby {
		wait = l.standby
		l.standby = min(l.standby*2, maxStandbyBackoff)
	} else {
		l.backoff = min(l.backoff*2, maxRetryBackoff)
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(wait):
	}
	l.attempt++
	return true, nil
}

// newTransport clones the default transport so this Client owns its own connection pool.
func newTransport() *http.Transport {
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		return def.Clone()
	}
	return &http.Transport{}
}

// redial drops the pooled connection before a 503 retry. The controller Service is a ClusterIP:
// kube-proxy binds a TCP connection to one replica for its whole life, so retrying on the
// keep-alive connection that just answered "not the leader" only ever reaches that same standby.
func (c *Client) redial() {
	c.tr.CloseIdleConnections()
}

// New returns a client for baseURL (no trailing slash) with a per-request timeout for
// Topology/Version (the polling/probe calls hc serves); diagnose deliberately does NOT share hc:
// hc.Timeout is sized for a quick topology/version poll (config.go's controller.timeout default is
// 10s) and would silently cap every diagnostics dispatch at that same ceiling no matter what
// timeout the caller passes Diagnose or the ?timeout= the controller itself is told to honour (up
// to diagnosticsTimeoutCap, 120s) -- an http.Client.Timeout applies to the whole round trip
// regardless of the context deadline passed alongside it, so the shorter of the two always wins.
func New(baseURL string, timeout time.Duration) *Client {
	tr := newTransport()
	fresh := newTransport()
	fresh.DisableKeepAlives = true
	return &Client{
		base:        baseURL,
		hc:          &http.Client{Timeout: timeout, Transport: tr},
		diagHC:      &http.Client{Transport: tr},
		tr:          tr,
		retryHC:     &http.Client{Timeout: timeout, Transport: fresh},
		retryDiagHC: &http.Client{Transport: fresh},
	}
}

// Topology fetches the live topology snapshot, retrying 503 (non-leader).
func (c *Client) Topology(ctx context.Context) (*Topology, error) {
	var t Topology
	if err := c.getJSON(ctx, "/api/v1/topology", &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// Version fetches the controller version, retrying 503 (non-leader).
func (c *Client) Version(ctx context.Context) (*Version, error) {
	var v Version
	if err := c.getJSON(ctx, "/api/v1/version", &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// DiagnoseRequest mirrors the controller's diagnosticsRequest body exactly
// (internal/controller/diagnostics.go).
type DiagnoseRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Type        string `json:"type"`
	Plane       string `json:"plane"`
	// DestinationAddress carries the address an external destination is probed at.
	DestinationKind    string `json:"destinationKind,omitempty"`
	DestinationAddress string `json:"destinationAddress,omitempty"`
	// Cycles is how many cycles an mtr runs; 0 is the agent's default (10).
	Cycles int `json:"cycles,omitempty"`
}

// DestinationKindExternal is DiagnoseRequest.DestinationKind's non-node value; a deliberate copy,
// not an import: this package must not depend on internal/controller.
const DestinationKindExternal = "external"

// Diagnose posts to the controller's on-demand diagnostics endpoint and returns the agent's
// model.CheckResult verbatim; so this client's own wait and the server's cap cannot disagree on the
// SIZE of the bound.
func (c *Client) Diagnose(ctx context.Context, req DiagnoseRequest, timeout time.Duration) (json.RawMessage, error) { //nolint:gocritic // hugeParam: DiagnoseRequest is a value-type request payload, mirroring the controller's own diagnosticsRequest, and is named in checks' controllerAPI interface -- every fake would have to change with it
	switch {
	case timeout <= 0, timeout > diagnosticsTimeoutCap:
		timeout = diagnosticsTimeoutCap
	case timeout < time.Second:
		// int(timeout.Seconds()) below truncates toward zero -- anything under
		// 1s would otherwise be encoded as the literal string "timeout=0".
		timeout = time.Second
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("controller diagnose: encode request: %w", err)
	}

	ladder := newRetryLadder()
	for {
		start := time.Now()
		_, diagHC := c.clientsFor(ladder.attempt)
		data, status, err := c.tryDiagnose(ctx, diagHC, body, timeout)
		elapsed := time.Since(start)
		switch {
		case err == nil && status == http.StatusOK:
			return data, nil
		case status == http.StatusServiceUnavailable:
			again, waitErr := ladder.again(ctx, c, data)
			if waitErr != nil {
				return nil, waitErr
			}
			if !again {
				return nil, fmt.Errorf("controller diagnose after %d attempts: %w", ladder.attempt, ErrUnavailable)
			}
		case status == http.StatusBadRequest:
			return nil, fmt.Errorf("controller diagnose: %w: %s", ErrBadRequest, bytes.TrimSpace(data))
		case status == http.StatusNotFound:
			return nil, fmt.Errorf("controller diagnose: %w: %s", ErrNoAgent, bytes.TrimSpace(data))
		case status == http.StatusBadGateway:
			return nil, fmt.Errorf("controller diagnose: %w: %s", ErrDispatch, bytes.TrimSpace(data))
		case status == http.StatusGatewayTimeout:
			return nil, fmt.Errorf("controller diagnose: %w: %s", ErrCheckTimeout, bytes.TrimSpace(data))
		case status == http.StatusNotImplemented:
			return nil, fmt.Errorf("controller diagnose: %w: %s", ErrExternalUnsupported, bytes.TrimSpace(data))
		case err != nil:
			return nil, diagnoseTransportError(err, timeout, elapsed)
		default:
			return nil, fmt.Errorf("controller diagnose: unexpected status %d", status)
		}
	}
}

// diagnoseTransportError explains a dispatch that produced no HTTP status at all. `Post
// "http://.../api/v1/diagnostics?timeout=110": EOF` is what the Console used to record in a run, and
// it names neither what happened nor which layer did it; an operator reading that has no way to tell
// a dead controller from an answer that was thrown away on the way back.
func diagnoseTransportError(err error, timeout, elapsed time.Duration) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return fmt.Errorf("controller diagnose: %w: the console stopped waiting after %s for a %s dispatch "+
			"(cut on the console side, the check may still be running): %w",
			ErrCheckTimeout, elapsed.Round(time.Millisecond), timeout, err)
	case connectionDroppedEarly(err):
		return fmt.Errorf("controller diagnose: %w: the controller closed the connection after %s "+
			"without answering a %s dispatch; the check may have completed on the agent and its result is lost "+
			"(cut by the controller HTTP server, not by the check): %w",
			ErrResultLost, elapsed.Round(time.Millisecond), timeout, err)
	default:
		return fmt.Errorf("controller diagnose: %w", err)
	}
}

// connectionDroppedEarly reports whether err is a connection that died mid-request rather than a
// refused dial or a DNS failure: an accepted request whose response never arrived.
func connectionDroppedEarly(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET)
}

// tryDiagnose issues one POST /api/v1/diagnostics attempt and returns the response body (capped to
// maxBodyBytes, exactly like tryOnce) alongside the status code; the request is bounded by a
// context derived here (timeout + diagnoseCtxSlack).
func (c *Client) tryDiagnose(ctx context.Context, hc *http.Client, body []byte, timeout time.Duration) (data []byte, status int, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout+diagnoseCtxSlack)
	defer cancel()

	endpoint := c.base + "/api/v1/diagnostics?timeout=" + strconv.Itoa(int(timeout.Seconds()))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req) //nolint:gosec // G704: base URL is operator config, not user input
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err = io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read body: %w", err)
	}
	return data, resp.StatusCode, nil
}

// MaxExternalChecksBodyBytes is the controller's limit on a PUT /api/v1/external-checks body
// (internal/controller: maxExternalChecksBodyBytes); the two must stay equal.
const MaxExternalChecksBodyBytes = 8 << 20

// ErrDesiredStateTooLarge is the controller's 413 to PutExternalChecks: it applied nothing, and every
// agent keeps the last assignment it accepted until the desired state shrinks.
var ErrDesiredStateTooLarge = errors.New("desired state exceeds the controller's request body limit")

// ExternalTarget is one continuous probe's destination.
type ExternalTarget struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Address string `json:"address"`
	Port    uint32 `json:"port"`
}

// ExternalCheckSpec is one continuous external check assigned to one agent; DefinitionID is
// correlation only and NEVER becomes a metric label (pb.ExternalCheckSpec's own comment).
type ExternalCheckSpec struct {
	DefinitionID string          `json:"definitionId"`
	Target       ExternalTarget  `json:"target"`
	CheckType    string          `json:"checkType"`
	IntervalNs   int64           `json:"intervalNs"`
	TimeoutNs    int64           `json:"timeoutNs"`
	Params       json.RawMessage `json:"params,omitempty"`
}

// externalChecksRequest is the PUT body: the WHOLE desired state.
type externalChecksRequest struct {
	Agents map[string][]ExternalCheckSpec `json:"agents"`
}

// ExternalChecksResult is the controller's 200 body.
type ExternalChecksResult struct {
	Agents  int      `json:"agents"`
	Changed int      `json:"changed"`
	Unknown []string `json:"unknown"`
}

// PutExternalChecks replaces the controller's ENTIRE continuous external-check assignment state
// with agents; it rides the same retry ladder Topology/Version/Diagnose use for 503.
func (c *Client) PutExternalChecks(ctx context.Context, agents map[string][]ExternalCheckSpec) (*ExternalChecksResult, error) {
	if agents == nil {
		// An explicit empty object, never a JSON null: the controller reads
		// "agents":{} as "no agent has any check" and sweeps every assignment,
		// which is the honest meaning of an empty desired state.
		agents = map[string][]ExternalCheckSpec{}
	}
	body, err := json.Marshal(externalChecksRequest{Agents: agents})
	if err != nil {
		return nil, fmt.Errorf("controller external-checks: encode request: %w", err)
	}

	ladder := newRetryLadder()
	for {
		hc, _ := c.clientsFor(ladder.attempt)
		data, status, err := c.tryPutExternalChecks(ctx, hc, body)
		switch {
		case err == nil && status == http.StatusOK:
			var out ExternalChecksResult
			if decErr := json.Unmarshal(data, &out); decErr != nil {
				return nil, fmt.Errorf("controller external-checks: decode response: %w", decErr)
			}
			return &out, nil
		case status == http.StatusServiceUnavailable:
			again, waitErr := ladder.again(ctx, c, data)
			if waitErr != nil {
				return nil, waitErr
			}
			if !again {
				return nil, fmt.Errorf("controller external-checks after %d attempts: %w", ladder.attempt, ErrUnavailable)
			}
		case status == http.StatusBadRequest:
			return nil, fmt.Errorf("controller external-checks: %w: %s", ErrBadRequest, bytes.TrimSpace(data))
		case status == http.StatusRequestEntityTooLarge:
			return nil, fmt.Errorf("controller external-checks: %w: %s", ErrDesiredStateTooLarge, bytes.TrimSpace(data))
		case err != nil:
			return nil, fmt.Errorf("controller external-checks: %w", err)
		default:
			return nil, fmt.Errorf("controller external-checks: unexpected status %d", status)
		}
	}
}

// tryPutExternalChecks issues one PUT attempt and returns the body (capped to maxBodyBytes, exactly
// like tryOnce/tryDiagnose) alongside the status.
func (c *Client) tryPutExternalChecks(ctx context.Context, hc *http.Client, body []byte) (data []byte, status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.base+"/api/v1/external-checks", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req) //nolint:gosec // G704: base URL is operator config, not user input
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err = io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read body: %w", err)
	}
	return data, resp.StatusCode, nil
}

// traceListBodyBytes bounds GET /api/v1/traces: the leader's ring holds at most 8 MiB of reports.
const traceListBodyBytes = 16 << 20

// Traces reads the leader's ring of episode traces that started at or after since (all when zero),
// oldest first. A controller that does not advertise "traces" has no such endpoint.
func (c *Client) Traces(ctx context.Context, since time.Time) ([]model.TraceReport, error) {
	path := "/api/v1/traces"
	if !since.IsZero() {
		path += "?since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	}
	var out struct {
		Traces []model.TraceReport `json:"traces"`
	}
	if err := c.getJSONLimit(ctx, path, &out, traceListBodyBytes); err != nil {
		return nil, err
	}
	return out.Traces, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	return c.getJSONLimit(ctx, path, out, maxBodyBytes)
}

func (c *Client) getJSONLimit(ctx context.Context, path string, out any, limit int64) error {
	ladder := newRetryLadder()
	for {
		hc, _ := c.clientsFor(ladder.attempt)
		status, errBody, err := c.tryOnce(ctx, hc, path, out, limit)
		switch {
		case err == nil && status == http.StatusOK:
			return nil
		case status == http.StatusServiceUnavailable:
			again, waitErr := ladder.again(ctx, c, errBody)
			if waitErr != nil {
				return waitErr
			}
			if !again {
				return fmt.Errorf("controller %s after %d attempts: %w", path, ladder.attempt, ErrUnavailable)
			}
		case err != nil:
			return fmt.Errorf("controller %s: %w", path, err)
		default:
			return fmt.Errorf("controller %s: unexpected status %d", path, status)
		}
	}
}

// tryOnce issues one GET; for a non-200 it returns the start of the body, which is how a standby
// is told apart from other 503s.
func (c *Client) tryOnce(ctx context.Context, hc *http.Client, path string, out any, limit int64) (status int, errBody []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, http.NoBody)
	if err != nil {
		return 0, nil, err
	}
	resp, err := hc.Do(req) //nolint:gosec // G704: base URL is operator config, not user input
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		errBody, _ = io.ReadAll(io.LimitReader(resp.Body, maxErrorPrefixBytes))
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodyBytes))
		return resp.StatusCode, errBody, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(out); err != nil {
		return resp.StatusCode, nil, fmt.Errorf("decode: %w", err)
	}
	return resp.StatusCode, nil, nil
}

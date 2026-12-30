package checker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

type TCPChecker struct {
	timeout time.Duration
	client  *http.Client
	dial    func(ctx context.Context, network, address string) (net.Conn, error)
}

func NewTCPChecker(timeout time.Duration) *TCPChecker {
	dialer := &net.Dialer{}
	c := &TCPChecker{timeout: timeout, dial: dialer.DialContext}
	// No timeouts of their own here: the probe's context carries the one deadline.
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return c.dial(ctx, network, address)
		},
		DisableKeepAlives: true,
		MaxIdleConns:      0,
	}
	c.client = &http.Client{Transport: transport}
	return c
}

func (c *TCPChecker) Name() model.CheckType {
	return model.CheckTCP
}

// MaxProbeDuration is the one deadline the connect and /readyz share.
func (c *TCPChecker) MaxProbeDuration() time.Duration {
	return c.timeout
}

func (c *TCPChecker) Check(ctx context.Context, target Target) model.CheckResult { //nolint:gocritic // hugeParam: Target is a VALUE by design -- a checker must not be able to mutate the caller's copy, and one 80-byte copy per probe is nothing next to the probe itself
	result := model.CheckResult{
		Type:      model.CheckTCP,
		Timestamp: time.Now(),
	}

	addr := net.JoinHostPort(target.PodIP, strconv.Itoa(target.Port))

	// One deadline for the connect and /readyz together, so a probe never outlives the timeout and
	// timeout < interval is the whole budget check.
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	connectStart := time.Now()
	conn, err := c.dial(ctx, "tcp", addr)
	connectDuration := time.Since(connectStart)

	if err != nil {
		result.Error = fmt.Sprintf("TCP connect failed: %v", err)
		result.Duration = connectDuration
		result.Details = &model.TCPDetails{Reason: tcpFailureReason(err, false)}
		return result
	}
	_ = conn.Close()

	// An external destination is not a kconmon agent: there is no /readyz behind that port, so the
	// connect IS the check. Asking anyway turned an open port into a reported failure.
	if target.External {
		result.Success = true
		result.Duration = connectDuration
		result.Details = &model.TCPDetails{ConnectTime: connectDuration, TotalTime: connectDuration}
		return result
	}

	url := fmt.Sprintf("http://%s/readyz", addr)
	// The request dials its own connection, and a failure before it has one is a connect failure.
	var connected atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(traced, http.MethodGet, url, http.NoBody)
	if err != nil {
		result.Error = fmt.Sprintf("creating request: %v", err)
		result.Details = &model.TCPDetails{ConnectTime: connectDuration, Reason: model.TCPReasonOther}
		return result
	}
	req.Header.Set("Connection", "close")

	totalStart := time.Now()
	resp, err := c.client.Do(req) //nolint:gosec // G704: SSRF by design — checker probes known pod IPs
	totalDuration := time.Since(totalStart)

	if err != nil {
		result.Error = fmt.Sprintf("HTTP readiness check failed: %v", err)
		result.Duration = totalDuration
		result.Details = &model.TCPDetails{
			ConnectTime: connectDuration,
			TotalTime:   totalDuration,
			Reason:      tcpFailureReason(err, connected.Load()),
		}
		return result
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	result.Success = resp.StatusCode == http.StatusOK
	result.Duration = totalDuration
	details := &model.TCPDetails{
		ConnectTime: connectDuration,
		TotalTime:   totalDuration,
	}
	result.Details = details

	if !result.Success {
		result.Error = fmt.Sprintf("unexpected status: %d", resp.StatusCode)
		details.Reason = model.TCPReasonReadinessStatus
	}

	return result
}

// tcpFailureReason classifies a failed dial (connected false) or a failed GET /readyz on a connection
// that was there. It goes by errno and Timeout(), so Linux and macOS spellings of one error land on
// one reason.
func tcpFailureReason(err error, connected bool) string {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return model.TCPReasonRefused
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED), errors.Is(err, syscall.EPIPE):
		return model.TCPReasonReset
	// ICMP unreachables arrive as these, as does a missing local route.
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH),
		errors.Is(err, syscall.EHOSTDOWN), errors.Is(err, syscall.ENETDOWN):
		return model.TCPReasonUnreachable
	case isTimeout(err):
		if connected {
			return model.TCPReasonReadinessTimeout
		}
		return model.TCPReasonTimeout
	}
	return model.TCPReasonOther
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

package checker

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestTCPCheckerSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	host, port := parseHostPort(t, srv.URL)

	c := NewTCPChecker(5 * time.Second)
	result := c.Check(context.Background(), Target{
		PodIP: host,
		Port:  port,
	})

	if !result.Success {
		t.Errorf("expected success, got error: %s", result.Error)
	}
	if result.Type != model.CheckTCP {
		t.Errorf("expected type TCP, got %s", result.Type)
	}

	details, ok := result.Details.(*model.TCPDetails)
	if !ok {
		t.Fatal("expected TCPDetails")
	}
	if details.ConnectTime <= 0 {
		t.Error("expected positive connect time")
	}
	if details.TotalTime <= 0 {
		t.Error("expected positive total time")
	}
}

func TestTCPCheckerConnectionRefused(t *testing.T) {
	c := NewTCPChecker(1 * time.Second)
	result := c.Check(context.Background(), Target{
		PodIP: "127.0.0.1",
		Port:  1, // unlikely to be open
	})

	if result.Success {
		t.Error("expected failure for connection refused")
	}
	if result.Error == "" {
		t.Error("expected error message")
	}
}

func TestTCPCheckerTimeout(t *testing.T) {
	c := NewTCPChecker(100 * time.Millisecond)

	// 192.0.2.1 is TEST-NET-1, should timeout
	result := c.Check(context.Background(), Target{
		PodIP: "192.0.2.1",
		Port:  80,
	})

	if result.Success {
		t.Error("expected failure for timeout")
	}
}

func TestTCPCheckerNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	host, port := parseHostPort(t, srv.URL)

	c := NewTCPChecker(5 * time.Second)
	result := c.Check(context.Background(), Target{
		PodIP: host,
		Port:  port,
	})

	if result.Success {
		t.Error("expected failure for non-200 status")
	}
	if result.Error == "" {
		t.Error("expected error message for non-200")
	}
}

func parseHostPort(t *testing.T, rawURL string) (host string, port int) {
	t.Helper()
	// rawURL is like "http://127.0.0.1:12345"
	for i := len(rawURL) - 1; i >= 0; i-- {
		if rawURL[i] == ':' {
			host = rawURL[7:i] // skip "http://"
			for _, c := range rawURL[i+1:] {
				port = port*10 + int(c-'0')
			}
			break
		}
	}
	return host, port
}

func tcpReason(t *testing.T, result model.CheckResult) string {
	t.Helper()
	if result.Success {
		t.Fatalf("probe succeeded, want a failure")
	}
	if result.Error == "" {
		t.Error("a failed probe lost its error text")
	}
	d, ok := result.Details.(*model.TCPDetails)
	if !ok {
		t.Fatalf("failed probe carries no TCPDetails (error %q)", result.Error)
	}
	return d.Reason
}

func closedPort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// rawListener runs serve on every accepted connection until the test ends.
func rawListener(t *testing.T, serve func(*net.TCPConn)) (host string, port int) {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c.(*net.TCPConn))
		}
	}()
	addr := l.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func TestTCPCheckerSuccessCarriesNoReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host, port := parseHostPort(t, srv.URL)

	result := NewTCPChecker(5*time.Second).Check(context.Background(), Target{PodIP: host, Port: port})
	if !result.Success {
		t.Fatalf("expected success, got %q", result.Error)
	}
	if d := result.Details.(*model.TCPDetails); d.Reason != "" {
		t.Errorf("successful probe carries reason %q", d.Reason)
	}
}

func TestTCPCheckerReasonRefusedOnAClosedPort(t *testing.T) {
	result := NewTCPChecker(time.Second).Check(context.Background(), Target{PodIP: "127.0.0.1", Port: closedPort(t)})
	if got := tcpReason(t, result); got != model.TCPReasonRefused {
		t.Errorf("closed port: reason %q, want %q (error %q)", got, model.TCPReasonRefused, result.Error)
	}
	if d := result.Details.(*model.TCPDetails); d.ConnectTime != 0 || d.TotalTime != 0 {
		t.Errorf("a refused connect reported timings %+v: nothing was measured", d)
	}
}

// The scheduler's deadline ending the connect is a timeout like the dialer's own.
func TestTCPCheckerReasonTimeoutOnAContextDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancel()
	result := NewTCPChecker(5*time.Second).Check(ctx, Target{PodIP: "127.0.0.1", Port: closedPort(t)})
	if got := tcpReason(t, result); got != model.TCPReasonTimeout {
		t.Errorf("expired context: reason %q, want %q (error %q)", got, model.TCPReasonTimeout, result.Error)
	}
}

// 192.0.2.1 (TEST-NET-1) answers nothing on most hosts; a VPN or a missing default route changes that,
// and the test then has nothing to measure.
func TestTCPCheckerReasonTimeoutOnABlackholedAddress(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		ctxBudget time.Duration
	}{
		{"dialer timeout", 200 * time.Millisecond, 0},
		{"context deadline", 5 * time.Second, 200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.ctxBudget > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.ctxBudget)
				defer cancel()
			}
			start := time.Now()
			result := NewTCPChecker(tc.timeout).Check(ctx, Target{PodIP: "192.0.2.1", Port: 80})
			if d, ok := result.Details.(*model.TCPDetails); result.Success || (ok && d.ConnectTime > 0) {
				t.Skip("192.0.2.1 accepted a connect on this host (a VPN or proxy intercepts TEST-NET-1)")
			}
			if d, ok := result.Details.(*model.TCPDetails); ok && d.Reason == model.TCPReasonUnreachable {
				t.Skipf("192.0.2.1 is unreachable rather than blackholed on this host: %s", result.Error)
			}
			if got := tcpReason(t, result); got != model.TCPReasonTimeout {
				t.Errorf("blackholed address: reason %q, want %q (error %q)", got, model.TCPReasonTimeout, result.Error)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("the probe took %v, past its 200ms deadline", took)
			}
		})
	}
}

func TestTCPCheckerReasonReadinessStatusOn503(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	host, port := parseHostPort(t, srv.URL)

	result := NewTCPChecker(5*time.Second).Check(context.Background(), Target{PodIP: host, Port: port})
	if got := tcpReason(t, result); got != model.TCPReasonReadinessStatus {
		t.Errorf("503: reason %q, want %q (error %q)", got, model.TCPReasonReadinessStatus, result.Error)
	}
	if !strings.Contains(result.Error, "503") {
		t.Errorf("error %q lost the status code", result.Error)
	}
	if d := result.Details.(*model.TCPDetails); d.ConnectTime <= 0 {
		t.Error("the connect that worked before the 503 was not measured")
	}
}

func TestTCPCheckerReasonReadinessTimeoutOnAHungHandler(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	host, port := parseHostPort(t, srv.URL)

	result := NewTCPChecker(200*time.Millisecond).Check(context.Background(), Target{PodIP: host, Port: port})
	if got := tcpReason(t, result); got != model.TCPReasonReadinessTimeout {
		t.Errorf("hung /readyz: reason %q, want %q (error %q)", got, model.TCPReasonReadinessTimeout, result.Error)
	}
	if d := result.Details.(*model.TCPDetails); d.ConnectTime <= 0 {
		t.Error("the connect that worked before the hang was not measured")
	}
}

func TestTCPCheckerReasonResetDuringReadiness(t *testing.T) {
	host, port := rawListener(t, func(c *net.TCPConn) {
		_ = c.SetLinger(0)
		_ = c.Close()
	})
	result := NewTCPChecker(2*time.Second).Check(context.Background(), Target{PodIP: host, Port: port})
	if got := tcpReason(t, result); got != model.TCPReasonReset {
		t.Errorf("reset /readyz: reason %q, want %q (error %q)", got, model.TCPReasonReset, result.Error)
	}
}

// The connect reasons the loopback cannot produce on demand, through the checker's own dial.
func TestTCPCheckerReasonFromTheDial(t *testing.T) {
	dialErr := func(errno syscall.Errno) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", errno)}
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"host unreachable", dialErr(syscall.EHOSTUNREACH), model.TCPReasonUnreachable},
		{"network unreachable", dialErr(syscall.ENETUNREACH), model.TCPReasonUnreachable},
		{"reset", dialErr(syscall.ECONNRESET), model.TCPReasonReset},
		{"refused", dialErr(syscall.ECONNREFUSED), model.TCPReasonRefused},
		{"dial timeout", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, model.TCPReasonTimeout},
		{"permission denied", dialErr(syscall.EACCES), model.TCPReasonOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewTCPChecker(time.Second)
			c.dial = func(context.Context, string, string) (net.Conn, error) { return nil, tc.err }
			result := c.Check(context.Background(), Target{PodIP: "10.0.0.1", Port: 8080})
			if got := tcpReason(t, result); got != tc.want {
				t.Errorf("reason %q, want %q", got, tc.want)
			}
			if !strings.Contains(result.Error, tc.err.Error()) {
				t.Errorf("error %q lost the dial error %q", result.Error, tc.err)
			}
		})
	}
}

// /readyz dials a connection of its own; when that dial fails, the probe failed to connect, whatever
// phase it was in.
func TestTCPCheckerReadinessDialFailureIsAConnectFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host, port := parseHostPort(t, srv.URL)

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
			model.TCPReasonRefused},
		{"timeout", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, model.TCPReasonTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewTCPChecker(2 * time.Second)
			var dials atomic.Int32
			var dialer net.Dialer
			c.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				if dials.Add(1) == 1 {
					return dialer.DialContext(ctx, network, address)
				}
				return nil, tc.err
			}
			result := c.Check(context.Background(), Target{PodIP: host, Port: port})
			if n := dials.Load(); n != 2 {
				t.Fatalf("the probe dialled %d times through the checker, want 2 (connect, then /readyz)", n)
			}
			if got := tcpReason(t, result); got != tc.want {
				t.Errorf("reason %q, want %q (error %q)", got, tc.want, result.Error)
			}
		})
	}
}

// checkers.tcp.timeout bounds the whole probe: the connect and GET /readyz share one deadline, so a
// probe never outlives it however the time splits between them, and the reason says which phase ran
// out.
func TestTCPCheckerOneDeadlineForConnectAndReadiness(t *testing.T) {
	const timeout = 400 * time.Millisecond
	const slack = 150 * time.Millisecond
	release := make(chan struct{})
	host, port := rawListener(t, func(c *net.TCPConn) {
		<-release
		_ = c.Close()
	})
	t.Cleanup(func() { close(release) })

	for _, tc := range []struct {
		name                     string
		connectDelay, readyDelay time.Duration
		want                     string
	}{
		{"silent peer after a quick connect", 0, 0, model.TCPReasonReadinessTimeout},
		{"slow connect, then a silent peer", 300 * time.Millisecond, 0, model.TCPReasonReadinessTimeout},
		{"slow connect, then a slow /readyz dial", 300 * time.Millisecond, 300 * time.Millisecond, model.TCPReasonTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewTCPChecker(timeout)
			var dials atomic.Int32
			var dialer net.Dialer
			c.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				delay := tc.connectDelay
				if dials.Add(1) > 1 {
					delay = tc.readyDelay
				}
				select {
				case <-time.After(delay):
				case <-ctx.Done():
				}
				return dialer.DialContext(ctx, network, address)
			}
			start := time.Now()
			result := c.Check(context.Background(), Target{PodIP: host, Port: port})
			if took := time.Since(start); took > timeout+slack {
				t.Errorf("the probe took %v, want at most its %v timeout (+%v slack)", took, timeout, slack)
			}
			if got := tcpReason(t, result); got != tc.want {
				t.Errorf("reason %q, want %q (error %q)", got, tc.want, result.Error)
			}
		})
	}
}

// Real error shapes from both phases, Linux and macOS spellings alike: the classification goes by
// errno and Timeout(), never by message text.
func TestTCPFailureReasonClassification(t *testing.T) {
	opErr := func(op string, errno syscall.Errno) error {
		return &net.OpError{Op: op, Net: "tcp", Err: os.NewSyscallError(op, errno)}
	}
	viaHTTP := func(err error) error { return &url.Error{Op: "Get", URL: "http://10.0.0.1:8080/readyz", Err: err} }
	for _, tc := range []struct {
		name      string
		err       error
		connected bool
		want      string
	}{
		{"refused", opErr("dial", syscall.ECONNREFUSED), false, model.TCPReasonRefused},
		{"reset", opErr("dial", syscall.ECONNRESET), false, model.TCPReasonReset},
		{"aborted", opErr("dial", syscall.ECONNABORTED), false, model.TCPReasonReset},
		{"broken pipe", opErr("write", syscall.EPIPE), true, model.TCPReasonReset},
		{"host unreachable", opErr("dial", syscall.EHOSTUNREACH), false, model.TCPReasonUnreachable},
		{"network unreachable", opErr("dial", syscall.ENETUNREACH), false, model.TCPReasonUnreachable},
		{"host down", opErr("dial", syscall.EHOSTDOWN), false, model.TCPReasonUnreachable},
		{"network down", opErr("dial", syscall.ENETDOWN), false, model.TCPReasonUnreachable},
		{"kernel connect timeout", opErr("dial", syscall.ETIMEDOUT), false, model.TCPReasonTimeout},
		{"dial deadline", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, false, model.TCPReasonTimeout},
		{"context deadline", context.DeadlineExceeded, false, model.TCPReasonTimeout},
		{"cancelled", context.Canceled, false, model.TCPReasonOther},
		{"permission denied", opErr("dial", syscall.EACCES), false, model.TCPReasonOther},
		{"unknown", errors.New("something else"), false, model.TCPReasonOther},
		// GET /readyz on a connection that was there.
		{"readiness deadline", viaHTTP(context.DeadlineExceeded), true, model.TCPReasonReadinessTimeout},
		{"readiness read deadline", viaHTTP(&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}), true,
			model.TCPReasonReadinessTimeout},
		{"readiness reset", viaHTTP(opErr("read", syscall.ECONNRESET)), true, model.TCPReasonReset},
		{"readiness eof", viaHTTP(io.EOF), true, model.TCPReasonOther},
		// GET /readyz whose own dial failed: a connect failure, whatever phase it happened in.
		{"readiness dial refused", viaHTTP(opErr("dial", syscall.ECONNREFUSED)), false, model.TCPReasonRefused},
		{"readiness dial timeout", viaHTTP(context.DeadlineExceeded), false, model.TCPReasonTimeout},
	} {
		if got := tcpFailureReason(tc.err, tc.connected); got != tc.want {
			t.Errorf("%s (%v, connected=%v): reason %q, want %q", tc.name, tc.err, tc.connected, got, tc.want)
		}
	}
}

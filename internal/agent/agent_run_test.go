package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/controller"
	"github.com/EsDmitrii/kconmon-ng/internal/controller/meshplan"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// freePorts reserves n distinct loopback TCP ports and releases them just
// before returning, so the caller can hand them to the agent under test.
func freePorts(t *testing.T, n int) []int {
	t.Helper()
	var lc net.ListenConfig
	listeners := make([]net.Listener, 0, n)
	ports := make([]int, 0, n)
	for range n {
		l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("reserving a port: %v", err)
		}
		listeners = append(listeners, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range listeners {
		_ = l.Close()
	}
	return ports
}

// The test needs known ports to dial. Check wildcard binds below the
// ephemeral range so parallel clients cannot take them between close and Run.
func healthTestPorts(t *testing.T) (int, int) {
	t.Helper()
	var lc net.ListenConfig
	var ports []int
	for range 100 {
		port := 16000 + rand.IntN(4000) //nolint:gosec // test listener port
		l, err := lc.Listen(t.Context(), "tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue
		}
		defer func() { _ = l.Close() }()
		ports = append(ports, port)
		if len(ports) == 2 {
			return ports[0], ports[1]
		}
	}
	t.Fatal("no free listener ports")
	return 0, 0
}

// testRunConfig disables the checkers and chooses distinct listener ports
// outside the usual ephemeral ranges for tests that dial the agent.
func testRunConfig(t *testing.T, controllerAddr string) *config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.GRPCPort = freeEchoPort(t)
	cfg.HTTPPort, cfg.MetricsPort = healthTestPorts(t)
	cfg.ControllerAddress = controllerAddr
	// Autodetect over the loopback controller is refused (peers cannot probe 127.0.0.1), and nothing
	// dials the agent's own address in these tests, so a documentation address stands in.
	cfg.Agent.AdvertiseAddress = "192.0.2.10"
	cfg.Checkers.TCP.Enabled = false
	cfg.Checkers.UDP.Enabled = false
	cfg.Checkers.ICMP.Enabled = false
	cfg.Checkers.DNS.Enabled = false
	cfg.Checkers.HTTP.Enabled = false
	return cfg
}

// startRun launches a.Run in a goroutine and wires a cleanup that cancels the
// run context and waits for Run to return, so no agent outlives its test.
func startRun(t *testing.T, a *Agent) chan error {
	t.Helper()
	// Every run ends in a shutdown, and a fake controller that never ACKs a Deregister (it lacks
	// the RPC, or the test stopped it) would hold that shutdown for the production budget.
	a.deregisterBudget = min(a.deregisterBudget, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		runErr <- a.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Log("agent Run did not exit within 10s after cancel")
		}
	})
	return runErr
}

func httpStatus(url string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func awaitHTTPStatus(t *testing.T, url string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	lastNote := "no response yet"
	for time.Now().Before(deadline) {
		code, err := httpStatus(url)
		if err == nil && code == want {
			return
		}
		if err != nil {
			lastNote = err.Error()
		} else {
			lastNote = fmt.Sprintf("status %d", code)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not return %d within %v (last: %s)", url, want, timeout, lastNote)
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

/*
M2-1: the health plane must be up while the very FIRST registration is still
retrying. The chart's startupProbe polls /healthz on the HTTP port with a 65s
budget, so an agent that stays dark while the controller is down takes the
whole DaemonSet into CrashLoopBackOff exactly when the cluster is in trouble.
*/
func TestHealthServesWhileControllerIsUnreachable(t *testing.T) {
	// A just-released loopback port refuses connections, so every Register
	// attempt fails fast with Unavailable and the retry loop spins forever.
	refused := freePorts(t, 1)[0]
	cfg := testRunConfig(t, fmt.Sprintf("127.0.0.1:%d", refused))

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	runErr := startRun(t, a)

	awaitHTTPStatus(t, fmt.Sprintf("http://127.0.0.1:%d/healthz", cfg.HTTPPort), http.StatusOK, 5*time.Second)
	awaitHTTPStatus(t, fmt.Sprintf("http://127.0.0.1:%d/healthz", cfg.MetricsPort), http.StatusOK, 5*time.Second)
	// Liveness without readiness: registration has not succeeded, so /readyz
	// must still refuse -- only the startup/liveness plane comes up early.
	awaitHTTPStatus(t, fmt.Sprintf("http://127.0.0.1:%d/readyz", cfg.HTTPPort), http.StatusServiceUnavailable, 5*time.Second)

	select {
	case exitErr := <-runErr:
		t.Fatalf("Run exited while the controller was merely unreachable: %v", exitErr)
	default:
	}
}

/*
M2-2: a controller drop (restart, upgrade, failover) must not stop the fleet's
probing. The agent keeps probing the last known peer list while it re-registers
in the background; pausing the scheduler here blinded every agent at once for
the whole duration of a controller outage.
*/
func TestProbesContinueAcrossControllerDrop(t *testing.T) {
	// The agent's own meta must pass the controller's validateAgentMeta.
	// Its advertised address (testRunConfig) is not loopback, so the
	// IPv4-loopback peer is not filtered out as self by Scheduler.UpdatePeers.
	// Node name and zone travel through the config now (M6-1); only the pod
	// env is still read directly.
	t.Setenv("KCONMON_NG_POD_NAME", "m2-agent-pod")

	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the controller: %v", err)
	}
	reg := controller.NewRegistry(30 * time.Second)
	// The fake peer's pod IP is loopback, so the agent's UDP probes land on
	// its own echo probe server and succeed.
	reg.Register(model.AgentInfo{ID: "m2-peer", NodeName: "m2-peer-node", PodName: "m2-peer-pod", PodIP: "127.0.0.1"})
	m := metrics.NewPrometheusMetrics("test_m2_ctrl", prometheus.NewRegistry())
	srv := controller.NewGRPCServer(reg, m, false, nil, false)
	gs := grpc.NewServer()
	srv.RegisterService(gs)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	cfg := testRunConfig(t, lis.Addr().String())
	cfg.Agent.NodeName = "m2-agent-node"
	cfg.Checkers.UDP.Enabled = true
	cfg.Checkers.UDP.Interval = 50 * time.Millisecond
	cfg.Checkers.UDP.ProbeTimeout = 250 * time.Millisecond
	cfg.Checkers.UDP.Packets = 1

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Count emitted probe results; installed before Run starts any goroutine.
	var probes atomic.Int64
	a.scheduler.handler = func(model.CheckResult) { probes.Add(1) }

	startRun(t, a)

	waitFor(t, 10*time.Second, "steady probing against the registered peer", func() bool {
		return probes.Load() >= 3
	})

	// Drop the controller: every stream breaks and re-registration begins.
	gs.Stop()

	// Let the drop propagate and any in-flight probe round finish.
	time.Sleep(500 * time.Millisecond)
	before := probes.Load()
	time.Sleep(1500 * time.Millisecond)
	after := probes.Load()
	if after <= before {
		t.Fatalf("probing stopped during the controller outage: %d probes before the window, %d after", before, after)
	}
}

// freeUDPPort reserves a UDP port on the wildcard address, the way ProbeServer binds, and releases
// it for the caller to bind: a loopback-only reservation misses a socket held on another address.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	conn, err := lc.ListenPacket(context.Background(), "udp", ":0")
	if err != nil {
		t.Fatalf("reserving a UDP port: %v", err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	return port
}

/*
The 2.4.0 sibling of the test above, which stays the regression for the zero-port fallback: a peer
that REPORTED its UDP echo port is probed there, end to end through Register and WatchPeers. The
fake peer's UDPPort names a second ProbeServer on loopback while the agent's own echo server keeps
answering on cfg.GRPCPort, so success alone proves nothing; closing the second server must make the
probes fail, which they only do if the peer's port, not the agent's own, was dialled.
*/
func TestProbesReachThePeerOnItsReportedUDPPort(t *testing.T) {
	t.Setenv("KCONMON_NG_POD_NAME", "m2-agent-pod")

	peerPort := freeUDPPort(t)
	peerEcho := NewProbeServer(peerPort)
	if err := peerEcho.ListenUDP(context.Background()); err != nil {
		t.Fatalf("starting the peer's echo server: %v", err)
	}
	t.Cleanup(func() { _ = peerEcho.Close() })

	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the controller: %v", err)
	}
	reg := controller.NewRegistry(30 * time.Second)
	reg.Register(model.AgentInfo{ID: "m2-peer", NodeName: "m2-peer-node", PodName: "m2-peer-pod", PodIP: "127.0.0.1", UDPPort: peerPort})
	m := metrics.NewPrometheusMetrics("test_peer_udp_port", prometheus.NewRegistry())
	srv := controller.NewGRPCServer(reg, m, false, nil, false)
	gs := grpc.NewServer()
	srv.RegisterService(gs)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	cfg := testRunConfig(t, lis.Addr().String())
	cfg.Agent.NodeName = "m2-agent-node"
	cfg.Checkers.UDP.Enabled = true
	cfg.Checkers.UDP.Interval = 50 * time.Millisecond
	cfg.Checkers.UDP.ProbeTimeout = 250 * time.Millisecond
	cfg.Checkers.UDP.Packets = 1

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var succeeded, failed atomic.Int64
	a.scheduler.handler = func(r model.CheckResult) {
		if r.Success {
			succeeded.Add(1)
		} else {
			failed.Add(1)
		}
	}

	startRun(t, a)

	waitFor(t, 10*time.Second, "successful probes against the peer's reported echo port", func() bool {
		return succeeded.Load() >= 3
	})

	// Take the peer's echo away. The agent's own echo server is still up on cfg.GRPCPort, so a
	// probe that fell back to it would keep succeeding.
	_ = peerEcho.Close()
	waitFor(t, 10*time.Second, "probes failing once the peer's reported echo port is gone", func() bool {
		return failed.Load() >= 3
	})
}

/*
Under a sparse plan the agent's peer list is a few agents, and its echo refuses the echo endpoint of
every registered agent all the same: the controller sends the fleet's with each peer list. A stranger
registered on 0 (older than 2.4.0) echoes on this agent's own port.
*/
func TestRunRefusesTheEchoOfAnAgentOutsideItsPlan(t *testing.T) {
	t.Setenv("KCONMON_NG_POD_NAME", "fleet-agent-pod")

	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the controller: %v", err)
	}
	reg := controller.NewRegistry(30 * time.Second)
	reg.Register(model.AgentInfo{ID: "peer", NodeName: "peer-node", PodIP: "10.0.0.2", UDPPort: 9191})
	reg.Register(model.AgentInfo{ID: "stranger", NodeName: "stranger-node", PodIP: "10.0.0.3", UDPPort: 9192})
	reg.Register(model.AgentInfo{ID: "old", NodeName: "old-node", PodIP: "10.0.0.4"})
	srv := controller.NewGRPCServer(reg, metrics.NewPrometheusMetrics("test_fleet_echo", prometheus.NewRegistry()), false, nil, false)
	srv.SetPeerPlan(meshplan.Plan{"fleet-agent-node-fleet-agent-pod": {"peer"}})
	gs := grpc.NewServer()
	srv.RegisterService(gs)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	cfg := testRunConfig(t, lis.Addr().String())
	cfg.Agent.NodeName = "fleet-agent-node"
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	startRun(t, a)

	self := netip.MustParseAddr(cfg.Agent.AdvertiseAddress)
	refused := func(src string) bool {
		return !a.probeServer.answers(netip.MustParseAddrPort(src), self, cfg.GRPCPort)
	}
	waitFor(t, 10*time.Second, "the fleet's echo endpoints to reach the echo", func() bool {
		return refused("10.0.0.3:9192")
	})
	if peers := a.scheduler.Peers(); len(peers) != 1 || peers[0].AgentID != "peer" {
		t.Fatalf("peers = %+v, want the plan's one", peers)
	}
	for _, src := range []string{"10.0.0.2:9191", fmt.Sprintf("10.0.0.4:%d", cfg.GRPCPort)} {
		if !refused(src) {
			t.Errorf("the echo answered %s, a registered agent's echo", src)
		}
	}
	if refused("10.0.0.3:45000") {
		t.Error("the echo refused a probe from an agent's ordinary port")
	}
}

// invalidArgumentRegistry rejects every registration the way the controller
// rejects a payload failing validateAgentMeta (missing downward-API env).
type invalidArgumentRegistry struct {
	pb.UnimplementedAgentRegistryServer
}

func (s *invalidArgumentRegistry) Register(context.Context, *pb.RegisterRequest) (*pb.RegisterResponse, error) {
	return nil, grpcstatus.Error(codes.InvalidArgument, "register: node name is empty")
}

/*
M2-3: InvalidArgument from Register is a configuration error -- the payload is
built from env/config fixed at startup, so retrying it can never succeed. Run
must fail fast with a distinct error instead of logging "controller not ready,
retrying" forever.
*/
func TestRunFailsFastWhenRegistrationIsRejectedAsInvalid(t *testing.T) {
	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the fake controller: %v", err)
	}
	gs := grpc.NewServer()
	pb.RegisterAgentRegistryServer(gs, &invalidArgumentRegistry{})
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	cfg := testRunConfig(t, lis.Addr().String())
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	runErr := startRun(t, a)

	select {
	case exitErr := <-runErr:
		if exitErr == nil {
			t.Fatal("Run returned nil for a registration the controller rejected as invalid")
		}
		st, ok := grpcstatus.FromError(exitErr)
		if !ok || st.Code() != codes.InvalidArgument {
			t.Fatalf("Run error must carry the InvalidArgument rejection, got: %v", exitErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run kept retrying a registration the controller rejected as invalid; a configuration error must fail fast")
	}
}

// lockedBuffer is a goroutine-safe io.Writer for capturing slog output written
// by the agent's background goroutines during a full Run().
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// rejectingReregisterRegistry accepts the first registration and rejects every
// later one as InvalidArgument, the way a controller whose validation tightened
// mid-life (upgrade) would. WatchPeers fails at once to force re-registration.
type rejectingReregisterRegistry struct {
	pb.UnimplementedAgentRegistryServer
	registerCalls atomic.Int64
}

func (s *rejectingReregisterRegistry) Register(_ context.Context, req *pb.RegisterRequest) (*pb.RegisterResponse, error) {
	if s.registerCalls.Add(1) > 1 {
		return nil, grpcstatus.Error(codes.InvalidArgument, "register: zone label is malformed")
	}
	return &pb.RegisterResponse{AgentId: req.GetAgent().GetId(), Agent: req.GetAgent()}, nil
}

func (s *rejectingReregisterRegistry) WatchPeers(*pb.WatchPeersRequest, grpc.ServerStreamingServer[pb.PeerUpdate]) error {
	return grpcstatus.Error(codes.Unavailable, "peer stream torn down")
}

/*
M2-3 symmetry for the RE-registration path: an InvalidArgument mid-life is a
configuration error and must be logged as one (ERROR, distinct message), not
as the generic "re-registration failed, retrying" WARN. Unlike the first
registration it must KEEP retrying: probes continue on the last known peer
list (M2-2), so the fleet loses nothing, and the rejection may be a transient
controller-side validation change during an upgrade.
*/
func TestReregisterLogsConfigRejectionAsErrorAndKeepsRetrying(t *testing.T) {
	logs := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the fake controller: %v", err)
	}
	reg := &rejectingReregisterRegistry{}
	gs := grpc.NewServer()
	pb.RegisterAgentRegistryServer(gs, reg)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	cfg := testRunConfig(t, lis.Addr().String())
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	runErr := startRun(t, a)

	// Three Register calls = initial success + a rejection + a retry AFTER that
	// rejection, proving the loop logs the config error but does not fail fast.
	waitFor(t, 20*time.Second, "a re-registration retry after an InvalidArgument rejection", func() bool {
		return reg.registerCalls.Load() >= 3
	})

	// M9-2: entering re-registration after a lost stream is counted, once per
	// entry, not once per retry inside it.
	if got := testutil.ToFloat64(a.metrics.AgentControllerReconnects.WithLabelValues()); got < 1 {
		t.Errorf("agent_controller_reconnects_total = %v after a forced re-registration, want >= 1", got)
	}

	select {
	case exitErr := <-runErr:
		t.Fatalf("Run exited on a re-registration rejection: %v", exitErr)
	default:
	}

	out := logs.String()
	if !strings.Contains(out, `level=ERROR msg="controller rejected the re-registration payload`) {
		t.Errorf("no ERROR log for the InvalidArgument re-registration rejection; logs:\n%s", out)
	}
	if strings.Contains(out, "re-registration failed, retrying") {
		t.Errorf("InvalidArgument rejection was logged with the generic retry WARN instead of a config-error message; logs:\n%s", out)
	}
}

// rejectingReadvertiseRegistry keeps the peer watch open, so only a reload registers again.
type rejectingReadvertiseRegistry struct {
	rejectingReregisterRegistry
}

func (*rejectingReadvertiseRegistry) WatchPeers(_ *pb.WatchPeersRequest, stream grpc.ServerStreamingServer[pb.PeerUpdate]) error {
	<-stream.Context().Done()
	return nil
}

// Re-advertising capabilities after a reload is a re-registration: a payload rejection is logged as
// the config error it is, and retried.
func TestReadvertiseLogsConfigRejectionAsErrorAndKeepsRetrying(t *testing.T) {
	logs := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the fake controller: %v", err)
	}
	reg := &rejectingReadvertiseRegistry{}
	gs := grpc.NewServer()
	pb.RegisterAgentRegistryServer(gs, reg)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	cfg := testRunConfig(t, lis.Addr().String())
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	startRun(t, a)
	waitFor(t, 10*time.Second, "the first registration", func() bool { return reg.registerCalls.Load() >= 1 })

	next := cloneConfig(cfg)
	next.Checkers.ICMP.Enabled = true
	a.ApplyConfig(next)
	waitFor(t, 20*time.Second, "a re-advertise retry after an InvalidArgument rejection", func() bool {
		return reg.registerCalls.Load() >= 3
	})

	if out := logs.String(); !strings.Contains(out, `level=ERROR msg="controller rejected the re-registration payload`) {
		t.Errorf("no ERROR log for the InvalidArgument rejection of a re-advertise; logs:\n%s", out)
	}
}

// shutdownRegistry is a controller for a whole Run: registration succeeds, the peer watch sends an
// empty FULL_SYNC (nothing at all when silent) and stays open, and Deregister calls onDeregister
// before it answers from the script.
type shutdownRegistry struct {
	scriptedDeregisterRegistry
	silent       bool
	watching     chan struct{}
	watchOnce    sync.Once
	onDeregister func()
}

func (s *shutdownRegistry) WatchPeers(_ *pb.WatchPeersRequest, stream grpc.ServerStreamingServer[pb.PeerUpdate]) error {
	s.watchOnce.Do(func() { close(s.watching) })
	if !s.silent {
		if err := stream.Send(&pb.PeerUpdate{Type: pb.PeerUpdate_FULL_SYNC}); err != nil {
			return err
		}
	}
	<-stream.Context().Done()
	return nil
}

func (s *shutdownRegistry) Deregister(ctx context.Context, req *pb.DeregisterRequest) (*emptypb.Empty, error) {
	if s.onDeregister != nil {
		s.onDeregister()
	}
	return s.scriptedDeregisterRegistry.Deregister(ctx, req)
}

// serveRegistry serves srv on loopback for the rest of the test and returns its address.
func serveRegistry(t *testing.T, srv pb.AgentRegistryServer) string {
	t.Helper()
	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the fake controller: %v", err)
	}
	gs := grpc.NewServer()
	pb.RegisterAgentRegistryServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	return lis.Addr().String()
}

// runUntil runs a until stop is called, which returns once Run has; runErr gets what Run returned.
func runUntil(t *testing.T, a *Agent) (stop func(), runErr <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		errc <- a.Run(ctx)
		close(done)
	}()
	t.Cleanup(cancel)
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("agent Run did not return within 10s of the shutdown")
		}
	}, errc
}

// Tests that never dial HTTP or metrics can let the OS choose both ports.
func unracedPorts(t *testing.T, cfg *config.Config) *config.Config {
	t.Helper()
	cfg.HTTPPort, cfg.MetricsPort = 0, 0
	return cfg
}

// ListenUDP binds IPv4 and IPv6 to the same port. Check both families
// below the default ephemeral ranges (Linux 32768+, macOS 49152+).
func freeEchoPort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	for range 100 {
		port := 20000 + rand.IntN(12768) //nolint:gosec // a port number, not a secret
		c4, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf(":%d", port))
		if err != nil {
			continue
		}
		c6, err := lc.ListenPacket(context.Background(), "udp6", fmt.Sprintf(":%d", port))
		_ = c4.Close()
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if c6 != nil {
			_ = c6.Close()
		}
		return port
	}
	t.Fatal("no UDP port below the ephemeral ranges is free in both families")
	return 0
}

// awaitReady waits up to 10s for readiness and fails with Run's own error if Run returns first, which
// would otherwise read as a slow start.
func awaitReady(t *testing.T, a *Agent, runErr <-chan error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !a.httpServer.Ready() {
		select {
		case err := <-runErr:
			t.Fatalf("Run returned before the agent became ready: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out after 10s waiting for the agent to become ready")
		}
	}
}

/*
On SIGTERM the agent first stops being a target (readiness off, probes paused), then deregisters,
retrying through a standby's refusal: peers and the controller must not see it serve after its
departure is on record.
*/
func TestRunDeregistersOnShutdownAfterDroppingReadinessAndProbes(t *testing.T) {
	captureLogs(t)
	t.Setenv("KCONMON_NG_POD_NAME", "shutdown-agent-pod")
	t.Setenv("KCONMON_NG_POD_UID", "uid-shutdown")

	var a *Agent
	var mu sync.Mutex
	var servingAtDeregister []bool
	srv := &shutdownRegistry{watching: make(chan struct{})}
	srv.script = []error{grpcstatus.Error(codes.Unavailable, "not the leader"), nil}
	srv.onDeregister = func() {
		a.scheduler.mu.RLock()
		paused := a.scheduler.paused
		a.scheduler.mu.RUnlock()
		mu.Lock()
		servingAtDeregister = append(servingAtDeregister, a.httpServer.Ready() || !paused)
		mu.Unlock()
	}
	var err error
	a, err = New(unracedPorts(t, testRunConfig(t, serveRegistry(t, srv))))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.deregisterBudget = 5 * time.Second

	stop, runErr := runUntil(t, a)
	awaitReady(t, a, runErr)
	stop()

	calls := srv.deregisterCalls()
	if len(calls) != 2 {
		t.Fatalf("controller saw %d Deregister calls at shutdown, want the refusal and the ACK", len(calls))
	}
	for i, req := range calls {
		if req.GetPodUid() != "uid-shutdown" {
			t.Errorf("Deregister call %d carried pod_uid %q, want uid-shutdown", i+1, req.GetPodUid())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for i, serving := range servingAtDeregister {
		if serving {
			t.Errorf("Deregister call %d arrived while the agent was still ready or probing", i+1)
		}
	}
}

// A SIGTERM before the first peer list arrived still leaves a registration behind, and the agent
// takes it back the same way.
func TestRunDeregistersWhenStoppedBeforeThePeerWatchConfirms(t *testing.T) {
	captureLogs(t)
	t.Setenv("KCONMON_NG_POD_NAME", "early-agent-pod")
	t.Setenv("KCONMON_NG_POD_UID", "uid-early")

	srv := &shutdownRegistry{silent: true, watching: make(chan struct{})}
	srv.script = []error{nil}
	a, err := New(unracedPorts(t, testRunConfig(t, serveRegistry(t, srv))))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.deregisterBudget = 5 * time.Second

	stop, runErr := runUntil(t, a)
	select {
	case <-srv.watching:
	case err := <-runErr:
		t.Fatalf("Run returned before the agent opened its peer watch: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the agent never opened its peer watch")
	}
	stop()

	calls := srv.deregisterCalls()
	if len(calls) != 1 || calls[0].GetPodUid() != "uid-early" {
		t.Fatalf("controller saw Deregister calls %v, want one carrying pod_uid uid-early", calls)
	}
}

/*
A re-registration in flight at SIGTERM must not commit after the departure: the controller would
take the pod back as registered and then as lost. The shutdown waits for it (its context is
already cancelled, so only for the RPC to return) before the first Deregister goes out.
*/
func TestRunDeregistersOnlyAfterAReregistrationInFlightReturns(t *testing.T) {
	logs := captureLogs(t)
	t.Setenv("KCONMON_NG_POD_NAME", "rereg-agent-pod")
	t.Setenv("KCONMON_NG_POD_UID", "uid-rereg")

	srv := &shutdownRegistry{watching: make(chan struct{})}
	srv.script = []error{nil}
	a, err := New(unracedPorts(t, testRunConfig(t, serveRegistry(t, srv))))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.deregisterBudget = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runErr := make(chan error, 1)
	go func() { runErr <- a.Run(ctx) }()
	awaitReady(t, a, runErr)

	// Stands in for the retry loop holding the lock around a Register call.
	a.reregMu.Lock()
	cancel()
	waitFor(t, 5*time.Second, "the shutdown to pause probing", func() bool {
		out := logs.String()
		i := strings.Index(out, "shutting down agent")
		return i >= 0 && strings.Contains(out[i:], "scheduler paused")
	})
	if n := len(srv.deregisterCalls()); n != 0 {
		t.Errorf("%d Deregister calls went out while a re-registration was still in flight", n)
	}
	a.reregMu.Unlock()

	select {
	case err := <-runErr:
		if err != nil {
			t.Errorf("Run returned %v from a clean shutdown", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent Run did not return after the re-registration let go")
	}
	if n := len(srv.deregisterCalls()); n != 1 {
		t.Errorf("%d Deregister calls after the re-registration returned, want 1", n)
	}
}

// An agent that fails after registering (a listener it cannot bind, say) restarts in a loop; each
// exit deregisters, so the controller sees departures, not an agent that keeps going lost.
func TestRunDeregistersWhenAListenerFailsAfterRegistration(t *testing.T) {
	captureLogs(t)
	t.Setenv("KCONMON_NG_POD_NAME", "crashing-agent-pod")
	t.Setenv("KCONMON_NG_POD_UID", "uid-crashing")

	srv := &shutdownRegistry{watching: make(chan struct{})}
	srv.script = []error{nil}
	cfg := testRunConfig(t, serveRegistry(t, srv))
	var lc net.ListenConfig
	taken, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf(":%d", cfg.MetricsPort))
	if err != nil {
		t.Fatalf("occupying the metrics port: %v", err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.deregisterBudget = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runErr := make(chan error, 1)
	go func() { runErr <- a.Run(ctx) }()

	select {
	case err := <-runErr:
		if err == nil {
			t.Error("Run returned nil although its metrics listener could not bind")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run kept going with a metrics listener that could not bind")
	}
	calls := srv.deregisterCalls()
	if len(calls) != 1 || calls[0].GetPodUid() != "uid-crashing" {
		t.Errorf("controller saw Deregister calls %v, want one carrying pod_uid uid-crashing", calls)
	}
}

// supersededRegistry refuses the first registrations the way the controller refuses an agent of an
// older pod while the newer pod's agent holds the node (DaemonSet maxSurge).
type supersededRegistry struct {
	pb.UnimplementedAgentRegistryServer
	calls atomic.Int32
}

func (s *supersededRegistry) Register(_ context.Context, req *pb.RegisterRequest) (*pb.RegisterResponse, error) {
	if s.calls.Add(1) <= 2 {
		return nil, grpcstatus.Error(codes.FailedPrecondition, "superseded by a newer agent pod on this node")
	}
	return &pb.RegisterResponse{AgentId: req.GetAgent().GetId()}, nil
}

// A superseded registration is not a configuration error: the agent keeps retrying until its pod
// goes, and never exits over it.
func TestRunRetriesASupersededRegistration(t *testing.T) {
	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the fake controller: %v", err)
	}
	reg := &supersededRegistry{}
	gs := grpc.NewServer()
	pb.RegisterAgentRegistryServer(gs, reg)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	a, err := New(testRunConfig(t, lis.Addr().String()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	runErr := startRun(t, a)
	waitFor(t, 15*time.Second, "a registration after two superseded refusals", func() bool { return reg.calls.Load() >= 3 })
	select {
	case err := <-runErr:
		t.Fatalf("Run exited (%v) over a superseded registration", err)
	default:
	}
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/controller"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// countingListener counts accepted connections so a test can tell a redial from a retry on the
// connection the agent already has.
type countingListener struct {
	net.Listener
	accepted atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

// TestGRPCClientReconnectOpensANewTransport is what lets a rejected agent move to the leader: the
// controller Service is a ClusterIP, so only a new TCP connection is load-balanced again. Retrying
// on the existing one pins the agent to the standby that just refused it.
func TestGRPCClientReconnectOpensANewTransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	lc := net.ListenConfig{}
	base, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	lis := &countingListener{Listener: base}

	reg := controller.NewRegistry(30 * time.Second)
	m := metrics.NewPrometheusMetrics("test_reconnect", prometheus.NewRegistry())
	// events disabled: this test only exercises the AgentRegistry registration path.
	srv := controller.NewGRPCServer(reg, m, false, nil, false)

	gs := grpc.NewServer()
	srv.RegisterService(gs)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	client, err := NewGRPCClient(base.Addr().String(), ClientSecurity{})
	if err != nil {
		t.Fatalf("NewGRPCClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	// PodIP is required by the controller's registration validation: an agent that cannot say where
	// it is becomes a peer every other agent probes at "".
	info := model.AgentInfo{ID: "agent-1", NodeName: "node-1", PodIP: "10.0.0.1"}
	if _, _, err := client.Register(ctx, info, checker.PeerPorts{HTTP: 8080}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	before := lis.accepted.Load()
	if before != 1 {
		t.Fatalf("server accepted %d connections for the first Register, want 1", before)
	}

	if err := client.Reconnect(); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}

	if _, _, err := client.Register(ctx, info, checker.PeerPorts{HTTP: 8080}); err != nil {
		t.Fatalf("Register after Reconnect: %v", err)
	}
	if got := lis.accepted.Load(); got <= before {
		t.Errorf("server accepted %d connections after Reconnect, want more than %d; the agent "+
			"stayed pinned to the replica that refused it", got, before)
	}
}

// TestShouldRedialOnlyForUnavailable bounds when the agent tears its transport down. Redialling on
// any error strands in-flight diagnostic tasks: the task arrived on the leader's stream, and the
// result would be reported over a fresh connection the Service may route to a standby, where no
// Dispatch is waiting for it.
func TestShouldRedialOnlyForUnavailable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"not the leader", grpcstatus.Error(codes.Unavailable, "not the leader"), true},
		{"wrapped unavailable", fmt.Errorf("registering agent: %w",
			grpcstatus.Error(codes.Unavailable, "not the leader")), true},
		{"unknown agent", grpcstatus.Error(codes.NotFound, "agent not registered"), false},
		{"deadline", grpcstatus.Error(codes.DeadlineExceeded, "too slow"), false},
		{"plain error", errors.New("boom"), false},
		{"no error", nil, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldRedial(tc.err); got != tc.want {
				t.Errorf("shouldRedial(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

/*
protoToTargets is where a peer's reported ports become what this agent dials (2.4.0). A peer older
than that reports none, and is probed on this agent's OWN ports: the fleet-wide contract such an
agent still assumes. Each port falls back on its own, so a half-reported peer is not all-or-nothing.
*/
func TestProtoToTargetsPrefersReportedPortsAndFallsBackToOwn(t *testing.T) {
	own := checker.PeerPorts{HTTP: 8080, UDP: 9090}
	peers := []*pb.AgentMeta{
		{Id: "new", NodeName: "node-new", PodIp: "10.0.0.2", Zone: "z1", HttpPort: 18080, UdpPort: 19090, MetricsPort: 19091},
		{Id: "old", NodeName: "node-old", PodIp: "10.0.0.3", Zone: "z2"},
		{Id: "half", NodeName: "node-half", PodIp: "10.0.0.4", Zone: "z3", HttpPort: 18081},
	}

	got := protoToTargets(peers, own)

	want := []checker.Target{
		{AgentID: "new", NodeName: "node-new", PodIP: "10.0.0.2", Zone: "z1", Port: 18080, UDPPort: 19090},
		{AgentID: "old", NodeName: "node-old", PodIP: "10.0.0.3", Zone: "z2", Port: 8080, UDPPort: 9090},
		{AgentID: "half", NodeName: "node-half", PodIP: "10.0.0.4", Zone: "z3", Port: 18081, UDPPort: 9090},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("protoToTargets =\n  %+v\nwant\n  %+v", got, want)
	}
	if got := protoToTargets(nil, own); len(got) != 0 {
		t.Errorf("an empty peer list produced %d targets", len(got))
	}
}

// A standby's refusal is retried at once, a dead transport keeps its backoff; the refusal usually
// arrives wrapped by the client method.
func TestIsStandbyRefusal(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{grpcstatus.Error(codes.Unavailable, "not the leader"), true},
		{fmt.Errorf("registering agent: %w", grpcstatus.Error(codes.Unavailable, "not the leader")), true},
		{fmt.Errorf("receiving task: %w", grpcstatus.Error(codes.Unavailable, "leadership lost")), true},
		{grpcstatus.Error(codes.Unavailable, "connection refused"), false},
		{grpcstatus.Error(codes.NotFound, "not the leader"), false},
		{errors.New("not the leader"), false},
		{nil, false},
	}
	for _, tc := range tests {
		if got := isStandbyRefusal(tc.err); got != tc.want {
			t.Errorf("isStandbyRefusal(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// recordingRegistry keeps what the agent sent on Register and Deregister.
type recordingRegistry struct {
	pb.UnimplementedAgentRegistryServer
	mu         sync.Mutex
	register   []*pb.RegisterRequest
	deregister []*pb.DeregisterRequest
}

func (s *recordingRegistry) Register(_ context.Context, req *pb.RegisterRequest) (*pb.RegisterResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.register = append(s.register, req)
	return &pb.RegisterResponse{AgentId: req.GetAgent().GetId(), Agent: req.GetAgent()}, nil
}

func (s *recordingRegistry) Deregister(_ context.Context, req *pb.DeregisterRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deregister = append(s.deregister, req)
	return &emptypb.Empty{}, nil
}

// The controller tells a pod that left with Deregister from one that went silent by its UID, so the
// UID has to travel on both calls, and as nothing at all from an external agent.
func TestRegisterAndDeregisterCarryThePodUID(t *testing.T) {
	for _, tc := range []struct{ name, uid string }{
		{"in-cluster", "4b0e2c3a-8d0f-4c43-9a8e-0c6f1d2a7b55"},
		{"external", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			var lc net.ListenConfig
			lis, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			rec := &recordingRegistry{}
			gs := grpc.NewServer()
			pb.RegisterAgentRegistryServer(gs, rec)
			go func() { _ = gs.Serve(lis) }()
			t.Cleanup(gs.Stop)

			client, err := NewGRPCClient(lis.Addr().String(), ClientSecurity{})
			if err != nil {
				t.Fatalf("NewGRPCClient: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })

			info := model.AgentInfo{ID: "worker-3-agent", NodeName: "worker-3", PodIP: "10.42.0.17", PodUID: tc.uid}
			if _, _, err = client.Register(ctx, info, checker.PeerPorts{}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			if err = client.Deregister(ctx); err != nil {
				t.Fatalf("Deregister: %v", err)
			}

			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.register) != 1 || len(rec.deregister) != 1 {
				t.Fatalf("server saw %d Register and %d Deregister calls, want 1 and 1",
					len(rec.register), len(rec.deregister))
			}
			if got := rec.register[0].GetAgent().GetPodUid(); got != tc.uid {
				t.Errorf("Register carried pod_uid %q, want %q", got, tc.uid)
			}
			if got := rec.deregister[0]; got.GetPodUid() != tc.uid || got.GetAgentId() != info.ID {
				t.Errorf("Deregister carried agent_id %q pod_uid %q, want %q and %q",
					got.GetAgentId(), got.GetPodUid(), info.ID, tc.uid)
			}
		})
	}
}

// scriptedDeregisterRegistry accepts registrations and answers Deregister from script, then with
// its last entry; it keeps every Deregister request.
type scriptedDeregisterRegistry struct {
	recordingRegistry
	script []error
}

func (s *scriptedDeregisterRegistry) Deregister(ctx context.Context, req *pb.DeregisterRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	n := len(s.deregister)
	s.deregister = append(s.deregister, req)
	err := s.script[min(n, len(s.script)-1)]
	s.mu.Unlock()
	if errors.Is(err, errHang) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// errHang in a script makes that call answer nothing until the caller gives up, like a replica on a
// frozen node.
var errHang = errors.New("hang")

func (s *scriptedDeregisterRegistry) deregisterCalls() []*pb.DeregisterRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.deregister)
}

// startScriptedController serves srv on a counting loopback listener and returns a client that has
// registered as an in-cluster pod.
func startScriptedController(t *testing.T, srv pb.AgentRegistryServer) (*GRPCClient, *countingListener, model.AgentInfo) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var lc net.ListenConfig
	base, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	lis := &countingListener{Listener: base}
	gs := grpc.NewServer()
	pb.RegisterAgentRegistryServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	client, err := NewGRPCClient(base.Addr().String(), ClientSecurity{})
	if err != nil {
		t.Fatalf("NewGRPCClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	info := model.AgentInfo{ID: "worker-3-agent", NodeName: "worker-3", PodIP: "10.42.0.17",
		PodUID: "4b0e2c3a-8d0f-4c43-9a8e-0c6f1d2a7b55"}
	if _, _, err = client.Register(ctx, info, checker.PeerPorts{}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return client, lis, info
}

// The departure is recorded against the pod UID, so a retry that lost it would be an ACK for
// nothing: every call carries it, the ones after a redial included.
func TestDeregisterRetriesCarryThePodUID(t *testing.T) {
	captureLogs(t)
	srv := &scriptedDeregisterRegistry{script: []error{
		grpcstatus.Error(codes.Unavailable, "not the leader"),
		grpcstatus.Error(codes.NotFound, "agent not registered"),
		nil,
	}}
	client, _, info := startScriptedController(t, srv)

	(&Agent{}).gracefulDeregister(client, time.Now().Add(10*time.Second))

	calls := srv.deregisterCalls()
	if len(calls) != 3 {
		t.Fatalf("server saw %d Deregister calls for two failures and an ACK, want 3", len(calls))
	}
	for i, req := range calls {
		if req.GetPodUid() != info.PodUID || req.GetAgentId() != info.ID {
			t.Errorf("Deregister call %d carried agent_id %q pod_uid %q, want %q and %q",
				i+1, req.GetAgentId(), req.GetPodUid(), info.ID, info.PodUID)
		}
	}
}

// A standby refuses leader-only RPCs; only a new connection through the Service can reach the
// leader, so the retry after "not the leader" goes out on a fresh transport.
func TestDeregisterRedialsAwayFromAStandby(t *testing.T) {
	captureLogs(t)
	srv := &scriptedDeregisterRegistry{script: []error{grpcstatus.Error(codes.Unavailable, "not the leader"), nil}}
	client, lis, _ := startScriptedController(t, srv)
	before := lis.accepted.Load()

	(&Agent{}).gracefulDeregister(client, time.Now().Add(10*time.Second))

	if n := len(srv.deregisterCalls()); n != 2 {
		t.Fatalf("server saw %d Deregister calls, want the refusal and the ACK", n)
	}
	if got := lis.accepted.Load(); got <= before {
		t.Errorf("server accepted %d connections, %d before the refusal: the retry stayed on the "+
			"connection the standby refused", got, before)
	}
}

// InvalidArgument from the server ends the loop after one call, without a redial.
func TestDeregisterIsNotRetriedAfterInvalidArgument(t *testing.T) {
	captureLogs(t)
	srv := &scriptedDeregisterRegistry{script: []error{grpcstatus.Error(codes.InvalidArgument, "deregister: agent id is empty")}}
	client, lis, _ := startScriptedController(t, srv)
	before := lis.accepted.Load()

	(&Agent{}).gracefulDeregister(client, time.Now().Add(10*time.Second))

	if n := len(srv.deregisterCalls()); n != 1 {
		t.Errorf("server saw %d Deregister calls after InvalidArgument, want 1", n)
	}
	if got := lis.accepted.Load(); got != before {
		t.Errorf("server accepted %d connections, %d before: InvalidArgument must not redial", got, before)
	}
}

// A replica that hangs instead of refusing would hold the connection until keepalive gives up on it;
// the call's own timeout moves the retry to a fresh connection, and the ACK comes well inside the
// budget.
func TestDeregisterRedialsAwayFromAHungReplica(t *testing.T) {
	logs := captureLogs(t)
	srv := &scriptedDeregisterRegistry{script: []error{errHang, nil}}
	client, lis, _ := startScriptedController(t, srv)
	before := lis.accepted.Load()
	a := &Agent{deregisterCallLimit: 200 * time.Millisecond}

	start := time.Now()
	a.gracefulDeregister(client, start.Add(5*time.Second))
	took := time.Since(start)

	if n := len(srv.deregisterCalls()); n != 2 {
		t.Fatalf("server saw %d Deregister calls, want the hung one and the ACK", n)
	}
	if got := lis.accepted.Load(); got <= before {
		t.Errorf("server accepted %d connections, %d before the hang: the retry stayed on the hung one", got, before)
	}
	if took > 2*time.Second || !strings.Contains(logs.String(), "attempts=2") {
		t.Errorf("ACK after %v; logs:\n%s", took, logs.String())
	}
}

package agent

import (
	"context"
	"io"
	"net"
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
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// silentEndpoint accepts TCP connections and never answers on them: from the client it reads as the
// old leader's pod on a hung node, which the Service keeps listing until the node turns NotReady.
func silentEndpoint(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = lis.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			_ = c.Close()
		}
	})
	return lis.Addr().String()
}

// hungRegistry is a replica whose process no longer answers once the connection is up.
type hungRegistry struct {
	pb.UnimplementedAgentRegistryServer
}

func (hungRegistry) Register(ctx context.Context, _ *pb.RegisterRequest) (*pb.RegisterResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

var testAgentInfo = model.AgentInfo{ID: "a", NodeName: "n", PodIP: "10.0.0.1"}

/*
Fable Go probe B1, kept: one Register over a connection that reaches a silent endpoint returned after
20 s, gRPC's default connect timeout, longer than the gap between a failover and the end of the new
leader's lost grace. It now gives up at the connect timeout.
*/
func TestFableProbeRegisterAgainstASilentEndpointReturnsAtTheConnectTimeout(t *testing.T) {
	c, err := NewGRPCClient(silentEndpoint(t), ClientSecurity{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err = c.Register(ctx, testAgentInfo, checker.PeerPorts{})
	took := time.Since(start)
	t.Logf("Register returned after %v: %v", took.Round(100*time.Millisecond), err)
	if st, _ := grpcstatus.FromError(err); st.Code() != codes.Unavailable {
		t.Fatalf("Register: %v, want Unavailable from the connect timeout", err)
	}
	if took > controllerConnectTimeout+time.Second {
		t.Errorf("Register took %v against a silent endpoint, want about %v", took, controllerConnectTimeout)
	}
}

// A replica that takes the connection and then hangs holds a Register for its call deadline, not until
// keepalive closes the transport.
func TestRegisterAgainstAHungReplicaReturnsAtTheCallDeadline(t *testing.T) {
	c, err := NewGRPCClient(serveRegistry(t, hungRegistry{}), ClientSecurity{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err = c.Register(ctx, testAgentInfo, checker.PeerPorts{})
	took := time.Since(start)
	if st, _ := grpcstatus.FromError(err); st.Code() != codes.DeadlineExceeded {
		t.Fatalf("Register: %v, want DeadlineExceeded", err)
	}
	if took > registerCallTimeout+time.Second {
		t.Errorf("Register took %v against a hung replica, want about %v", took, registerCallTimeout)
	}
	if !redialsCall(err) {
		t.Error("a Register that ran out its deadline keeps the connection to the hung replica")
	}
}

func TestNextRegisterWait(t *testing.T) {
	refused := grpcstatus.Error(codes.Unavailable, "connection refused")
	standby := grpcstatus.Error(codes.Unavailable, "not the leader")
	for _, tc := range []struct {
		name  string
		err   error
		took  time.Duration
		grown time.Duration
		want  time.Duration
	}{
		{"refused at once: grown", refused, 10 * time.Millisecond, 4 * time.Second, 4 * time.Second},
		{"refused at once: capped", refused, 10 * time.Millisecond, time.Minute, reregisterMaxWait},
		{"a standby refuses", standby, 10 * time.Millisecond, 8 * time.Second, standbyRetryWait},
		{"the connect timeout ran out", grpcstatus.Error(codes.Unavailable, "i/o timeout"), controllerConnectTimeout, 8 * time.Second, 0},
		{"the call deadline ran out", grpcstatus.Error(codes.DeadlineExceeded, "deadline"), registerCallTimeout, 8 * time.Second, 0},
		{"joined a connection attempt that then timed out", grpcstatus.Error(codes.Unavailable, "i/o timeout"), 1500 * time.Millisecond, 8 * time.Second, 0},
		{"refused just under the pace", refused, standbyRetryWait - time.Millisecond, 8 * time.Second, 8 * time.Second},
	} {
		if got := nextRegisterWait(tc.err, tc.took, tc.grown, reregisterMaxWait); got != tc.want {
			t.Errorf("%s: nextRegisterWait = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// clusterIPProxy stands in for the controller's ClusterIP Service: every new connection goes to the
// next backend of its script, then to fallback; drop cuts every connection open now.
type clusterIPProxy struct {
	mu       sync.Mutex
	backends map[string]string // name to address; "silent" is never dialled
	script   []string
	fallback string
	open     []net.Conn
	picked   []string
}

func newClusterIPProxy(t *testing.T, backends map[string]string, fallback string) (*clusterIPProxy, string) {
	t.Helper()
	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &clusterIPProxy{backends: backends, fallback: fallback}
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			p.route(c)
		}
	}()
	t.Cleanup(func() { _ = lis.Close(); p.drop(nil, "") })
	return p, lis.Addr().String()
}

func (p *clusterIPProxy) route(c net.Conn) {
	p.mu.Lock()
	name := p.fallback
	if len(p.script) > 0 {
		name, p.script = p.script[0], p.script[1:]
	}
	p.picked = append(p.picked, name)
	p.open = append(p.open, c)
	p.mu.Unlock()
	if name == "silent" {
		go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }()
		return
	}
	var d net.Dialer
	b, err := d.DialContext(context.Background(), "tcp", p.backends[name])
	if err != nil {
		_ = c.Close()
		return
	}
	p.mu.Lock()
	p.open = append(p.open, b)
	p.mu.Unlock()
	go func() { _, _ = io.Copy(b, c); _ = b.Close(); _ = c.Close() }()
	go func() { _, _ = io.Copy(c, b); _ = b.Close(); _ = c.Close() }()
}

// drop closes every open connection and installs the script and fallback for the next ones.
func (p *clusterIPProxy) drop(script []string, fallback string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.open {
		_ = c.Close()
	}
	p.open = nil
	p.script = script
	if fallback != "" {
		p.fallback = fallback
	}
}

// registerTimes is a leader that notes when each registration was accepted.
type registerTimes struct {
	*controller.GRPCServer
	mu sync.Mutex
	at []time.Time
}

func (r *registerTimes) Register(ctx context.Context, req *pb.RegisterRequest) (*pb.RegisterResponse, error) {
	resp, err := r.GRPCServer.Register(ctx, req)
	if err == nil {
		r.mu.Lock()
		r.at = append(r.at, time.Now())
		r.mu.Unlock()
	}
	return resp, err
}

func (r *registerTimes) first() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.at) == 0 {
		return time.Time{}, false
	}
	return r.at[0], true
}

func newLeader(t *testing.T) (*registerTimes, *controller.Registry, string) {
	t.Helper()
	reg := controller.NewRegistry(30 * time.Second)
	srv := controller.NewGRPCServer(reg, metrics.NewPrometheusMetrics("test_b1_ctrl", prometheus.NewRegistry()), false, nil, false)
	rt := &registerTimes{GRPCServer: srv}
	return rt, reg, serveRegistry(t, rt)
}

/*
Fable Go B1 end to end: the leader's node hangs. The agent's stream dies, and the Service still hands
out the old leader's pod: the agent's next connections meet a silent endpoint, a replica that takes
the connection and hangs, and two more silent ones before the new leader. The agent must be
registered with the new leader inside model.PresenceGrace of losing its stream, or the new leader
reads a healthy node lost. With the 2.x dial (20 s connect, no call deadline, no redial on a timeout,
the backoff growing after each silent attempt) it was not, or never.
*/
func TestReregistrationAfterTheLeadersNodeHangsFitsTheLostGrace(t *testing.T) {
	if testing.Short() {
		t.Skip("runs for about 15 s of wall time")
	}
	t.Setenv("KCONMON_NG_POD_NAME", "b1-agent-pod")
	_, oldReg, oldAddr := newLeader(t)
	newer, _, newAddr := newLeader(t)
	proxy, svc := newClusterIPProxy(t, map[string]string{
		"old": oldAddr, "new": newAddr, "hung": serveRegistry(t, hungRegistry{}),
	}, "old")

	cfg := testRunConfig(t, svc)
	cfg.Agent.NodeName = "b1-agent-node"
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	startRun(t, a)
	waitFor(t, 10*time.Second, "registered with the old leader", func() bool { return oldReg.Count() == 1 })
	time.Sleep(500 * time.Millisecond) // the peer watch is up

	lostAt := time.Now()
	proxy.drop([]string{"silent", "hung", "silent", "silent"}, "new")
	waitFor(t, model.PresenceGrace+20*time.Second, "registered with the new leader", func() bool {
		_, ok := newer.first()
		return ok
	})
	at, _ := newer.first()
	proxy.mu.Lock()
	picked := append([]string(nil), proxy.picked...)
	proxy.mu.Unlock()
	t.Logf("re-registered %v after the stream was lost; connections: %v", at.Sub(lostAt).Round(100*time.Millisecond), picked)
	if took := at.Sub(lostAt); took > model.PresenceGrace {
		t.Errorf("re-registered %v after the stream was lost, past the lost grace of %v", took, model.PresenceGrace)
	}
}

// hungHeartbeats is a replica that takes heartbeats and never answers them.
type hungHeartbeats struct {
	pb.UnimplementedAgentRegistryServer
	calls atomic.Int32
}

func (h *hungHeartbeats) Heartbeat(ctx context.Context, _ *pb.HeartbeatRequest) (*emptypb.Empty, error) {
	h.calls.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

// A heartbeat stuck on a hung replica gives up at the next tick instead of holding every later one.
func TestAHeartbeatStuckOnAHungReplicaDoesNotHoldTheNext(t *testing.T) {
	h := &hungHeartbeats{}
	c, err := NewGRPCClient(serveRegistry(t, h), ClientSecurity{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.StartHeartbeat(ctx, 100*time.Millisecond)
	waitFor(t, 5*time.Second, "a third heartbeat at the hung replica", func() bool { return h.calls.Load() >= 3 })
}

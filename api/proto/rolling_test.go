package proto_test

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	old "github.com/EsDmitrii/kconmon-ng/api/proto/testdata/v252"
	"github.com/EsDmitrii/kconmon-ng/internal/agent"
	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/controller"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// testdata/v252 is git show bcb4abc:api/proto/{kconmon,kconmon_grpc}.pb.go.
// Only the descriptor registries are private. Message names, field numbers
// and gRPC method paths are unchanged and exercised over a real connection.
func rollingServer(t *testing.T, server *grpc.Server) string {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(l) }()
	t.Cleanup(server.Stop)
	return l.Addr().String()
}

const rollingID = "a/agent"

func TestAgent252Controller30(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reg := controller.NewRegistry(time.Minute)
	reg.Register(model.AgentInfo{ID: "b/agent", NodeName: "b", PodIP: "10.0.0.2", HostIP: "192.0.2.2", UplinkGateway: "192.0.2.1", HTTPPort: 8080})
	srv := controller.NewGRPCServer(reg, metrics.NewPrometheusMetrics("rolling", prometheus.NewRegistry()), false, nil, false)
	gs := grpc.NewServer()
	srv.RegisterService(gs)
	conn, err := grpc.NewClient(rollingServer(t, gs), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	c := old.NewAgentRegistryClient(conn)
	resp, err := c.Register(ctx, &old.RegisterRequest{Agent: &old.AgentMeta{Id: rollingID, NodeName: "a", PodName: "agent", PodIp: "10.0.0.1"}})
	if err != nil || resp.GetAgentId() != rollingID || len(resp.GetPeers()) != 1 {
		t.Fatalf("register: %v %v", resp, err)
	}
	if _, err = c.Heartbeat(ctx, &old.HeartbeatRequest{AgentId: rollingID}); err != nil {
		t.Fatal(err)
	}
	peers, err := c.WatchPeers(ctx, &old.WatchPeersRequest{AgentId: rollingID})
	if err != nil {
		t.Fatal(err)
	}
	sync, err := peers.Recv()
	if err != nil || sync.GetType() != old.PeerUpdate_FULL_SYNC || len(sync.GetPeers()) != 1 || sync.GetPeers()[0].GetPodIp() != "10.0.0.2" || sync.GetPeers()[0].GetHttpPort() != 8080 {
		t.Fatalf("watch: %v %v", sync, err)
	}
	tasks, err := c.WatchTasks(ctx, &old.WatchTasksRequest{AgentId: rollingID})
	if err != nil {
		t.Fatal(err)
	}
	tm := srv.TaskManager()
	for tm.SubscriberCount() == 0 {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	done := make(chan error, 1)
	go func() {
		task, recvErr := tasks.Recv()
		if recvErr == nil {
			_, recvErr = c.ReportTaskResult(ctx, &old.TaskResult{AgentId: rollingID, TaskId: task.GetTaskId(), Success: task.GetCheckType() == "tcp", DetailsJson: []byte("{}")})
		}
		done <- recvErr
	}()
	res, err := tm.Dispatch(ctx, rollingID, &pb.TaskRequest{TaskId: "t1", CheckType: "tcp", Target: &pb.AgentMeta{NodeName: "b", PodIp: "10.0.0.2"}})
	if err != nil || !res.GetSuccess() || string(res.GetDetailsJson()) != "{}" {
		t.Fatalf("result: %v %v", res, err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

// The old service implements only RPCs under test. ReportTrace must be
// absent from the service descriptor, even when the new client requests it.
type registry252 struct {
	old.UnimplementedAgentRegistryServer
	peer   *old.AgentMeta
	result chan *old.TaskResult
}

func (s *registry252) Register(_ context.Context, r *old.RegisterRequest) (*old.RegisterResponse, error) {
	a := r.GetAgent()
	if a.GetId() != rollingID || a.GetNodeName() != "a" || a.GetPodIp() != "10.0.0.1" {
		return nil, status.Error(codes.InvalidArgument, "registration fields changed")
	}
	return &old.RegisterResponse{AgentId: a.GetId(), Peers: []*old.AgentMeta{s.peer}}, nil
}

func (s *registry252) WatchPeers(r *old.WatchPeersRequest, stream old.AgentRegistry_WatchPeersServer) error {
	if r.GetAgentId() != rollingID {
		return status.Error(codes.NotFound, "unknown agent")
	}
	return stream.Send(&old.PeerUpdate{Type: old.PeerUpdate_FULL_SYNC, Peers: []*old.AgentMeta{s.peer}})
}

func (s *registry252) ReportTaskResult(_ context.Context, r *old.TaskResult) (*emptypb.Empty, error) {
	s.result <- r
	return &emptypb.Empty{}, nil
}

func TestAgent30Controller252(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gs := grpc.NewServer()
	srv := &registry252{peer: &old.AgentMeta{Id: "b/agent", PodIp: "10.0.0.2", NodeName: "b", HttpPort: 8080}, result: make(chan *old.TaskResult, 1)}
	old.RegisterAgentRegistryServer(gs, srv)
	c, err := agent.NewGRPCClient(rollingServer(t, gs), agent.ClientSecurity{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	c.SetUplinkGateway(func() string { return "192.0.2.1" })
	agents, _, err := c.Register(ctx, model.AgentInfo{ID: rollingID, NodeName: "a", PodIP: "10.0.0.1", PodUID: "uid-a", HostIP: "192.0.2.3"}, checker.PeerPorts{})
	if err != nil || len(agents) != 1 || agents[0].NodeName != "b" {
		t.Fatalf("register: %v %v", agents, err)
	}
	var peers []checker.Target
	c.OnPeersUpdate(func(p []checker.Target) { peers = p })
	if err = c.WatchPeers(ctx, checker.PeerPorts{}); !errors.Is(err, io.EOF) {
		t.Fatalf("watch: %v", err)
	}
	if len(peers) != 1 || peers[0].PodIP != "10.0.0.2" || peers[0].Port != 8080 || peers[0].Lost || peers[0].HostIP != "" || peers[0].Gateway != "" {
		t.Fatalf("peers: %+v", peers)
	}
	if err = c.ReportTrace(ctx, &model.TraceReport{ID: "r1", SourceNode: "a"}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("old ReportTrace: %v", err)
	}
	if err = c.ReportTaskResult(ctx, &pb.TaskResult{TaskId: "t1", AgentId: rollingID, Success: true, DetailsJson: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	got := <-srv.result
	if got.GetAgentId() != rollingID || got.GetTaskId() != "t1" || !got.GetSuccess() || string(got.GetDetailsJson()) != "{}" {
		t.Fatalf("result: %v", got)
	}
}

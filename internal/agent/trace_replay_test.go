package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

type replayRegistry struct {
	shutdownRegistry
	disconnect chan struct{}
	once       sync.Once
	delivered  chan struct{}
}

func (s *replayRegistry) ReportTrace(context.Context, *pb.TraceReportRequest) (*emptypb.Empty, error) {
	select {
	case s.delivered <- struct{}{}:
	default:
	}
	return &emptypb.Empty{}, nil
}

func (s *replayRegistry) WatchPeers(req *pb.WatchPeersRequest, stream grpc.ServerStreamingServer[pb.PeerUpdate]) error {
	first := false
	s.once.Do(func() { first = true })
	if first {
		select {
		case <-s.disconnect:
		case <-stream.Context().Done():
		}
		return nil
	}
	return s.shutdownRegistry.WatchPeers(req, stream)
}

func TestTraceReplayAfterWatchReconnect(t *testing.T) {
	t.Setenv("KCONMON_NG_POD_NAME", "replay-pod")
	t.Setenv("KCONMON_NG_HOST_NETWORK", "")
	t.Setenv(hostIPsEnv, "")
	srv := &replayRegistry{disconnect: make(chan struct{}), delivered: make(chan struct{}, 2)}
	srv.watching = make(chan struct{})
	srv.script = []error{nil}
	a, err := New(unracedPorts(t, testRunConfig(t, serveRegistry(t, srv))))
	if err != nil {
		t.Fatal(err)
	}
	if a.info.HostIP != "" {
		t.Fatal("pod address used as host IP")
	}
	a.traces.ring.add(&model.TraceReport{ID: "queued", End: time.Now()})
	stop, errs := runUntil(t, a)
	defer stop()
	for i := range 2 {
		select {
		case <-srv.delivered:
		case err := <-errs:
			t.Fatalf("early exit: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatalf("missing delivery %d", i)
		}
		if i == 0 {
			close(srv.disconnect)
		}
	}
	stop()
	if a.traces.root.Err() == nil {
		t.Fatal("trace workers outlived Run")
	}
}

package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"google.golang.org/grpc/codes"
)

func boundsMeta(mod func(m *pb.AgentMeta)) *pb.AgentMeta {
	m := &pb.AgentMeta{Id: "node-a-agent-a", NodeName: "node-a", PodName: "agent-a", PodIp: "10.0.0.1", PodUid: "uid-a",
		Zone: "zone-a", Labels: map[string]string{"example.com/role": "edge"}, Capabilities: []string{"plane:tcp"}}
	if mod != nil {
		mod(m)
	}
	return m
}

func manyLabels(n int) map[string]string {
	out := make(map[string]string, n)
	for i := range n {
		out[fmt.Sprintf("example.com/k%d", i)] = "v"
	}
	return out
}

func manyCapabilities(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("cap:%d", i)
	}
	return out
}

// Register refuses an identity field, a label or a capability past its bound, or one with a control
// character, before anything reaches the registry; at the bound it registers.
func TestRegisterBoundsWhatItKeeps(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	labelKey := func(n int) string { return long(253) + "/" + long(n-254) }
	cases := []struct {
		name string
		mod  func(m *pb.AgentMeta)
		want string // "" registers; otherwise the message names this
	}{
		{"as an agent sends it", nil, ""},
		{"agent id at the bound", func(m *pb.AgentMeta) { m.Id = long(maxAgentIDLen) }, ""},
		{"agent id past it", func(m *pb.AgentMeta) { m.Id = long(maxAgentIDLen + 1) }, "agent id"},
		{"node name at the bound", func(m *pb.AgentMeta) { m.NodeName = long(maxNameLen) }, ""},
		{"node name past it", func(m *pb.AgentMeta) { m.NodeName = long(maxNameLen + 1) }, "node name"},
		{"node name with a newline", func(m *pb.AgentMeta) { m.NodeName = "node-a\nfake log line" }, "node name has a control character"},
		{"pod name past the bound", func(m *pb.AgentMeta) { m.PodName = long(maxNameLen + 1) }, "pod name"},
		{"pod name with a NUL", func(m *pb.AgentMeta) { m.PodName = "agent\x00a" }, "pod name has a control character"},
		{"zone past the bound", func(m *pb.AgentMeta) { m.Zone = long(maxZoneLen + 1) }, "zone"},
		{"zone with an escape", func(m *pb.AgentMeta) { m.Zone = "zone\x1b[31m" }, "zone has a control character"},
		{"pod_uid with a tab", func(m *pb.AgentMeta) { m.PodUid = "uid\ta" }, "pod_uid has a control character"},
		{"labels at the bound", func(m *pb.AgentMeta) { m.Labels = manyLabels(maxLabels) }, ""},
		{"labels past it", func(m *pb.AgentMeta) { m.Labels = manyLabels(maxLabels + 1) }, "labels, more than"},
		{"empty label key", func(m *pb.AgentMeta) { m.Labels = map[string]string{"": "v"} }, "label key is empty"},
		{"label key at the bound", func(m *pb.AgentMeta) { m.Labels = map[string]string{labelKey(maxLabelKeyLen): "v"} }, ""},
		{"label key past it", func(m *pb.AgentMeta) { m.Labels = map[string]string{labelKey(maxLabelKeyLen + 1): "v"} }, "label key"},
		{"label value at the bound", func(m *pb.AgentMeta) { m.Labels = map[string]string{"k": long(maxLabelValueLen)} }, ""},
		{"label value past it", func(m *pb.AgentMeta) { m.Labels = map[string]string{"k": long(maxLabelValueLen + 1)} }, `label "k"'s value`},
		{"label value with a carriage return", func(m *pb.AgentMeta) { m.Labels = map[string]string{"k": "v\r"} }, "control character"},
		{"capabilities at the bound", func(m *pb.AgentMeta) { m.Capabilities = manyCapabilities(maxCapabilities) }, ""},
		{"capabilities past it", func(m *pb.AgentMeta) { m.Capabilities = manyCapabilities(maxCapabilities + 1) }, "capabilities, more than"},
		{"a capability past its bound", func(m *pb.AgentMeta) { m.Capabilities = []string{long(maxCapabilityLen + 1)} }, "a capability"},
		{"a non-ASCII name is not a control character", func(m *pb.AgentMeta) { m.NodeName = "узел-a" }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, reg, _ := newPresenceServer(t, true)
			meta := boundsMeta(tc.mod)
			_, err := srv.Register(context.Background(), &pb.RegisterRequest{Agent: meta})
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Register: %v", err)
				}
				return
			}
			wantGRPCCode(t, err, codes.InvalidArgument, tc.want)
			if reg.Count() != 0 {
				t.Error("a refused registration reached the registry")
			}
		})
	}
}

// The calls after Register log the agent id and key streams by it: past the bound they are refused.
func TestCallsAfterRegisterBoundTheAgentID(t *testing.T) {
	srv, _, _ := newPresenceServer(t, true)
	ctx := context.Background()
	for _, id := range []string{strings.Repeat("a", maxAgentIDLen+1), "agent\nforged log line"} {
		_, err := srv.Heartbeat(ctx, &pb.HeartbeatRequest{AgentId: id})
		wantGRPCCode(t, err, codes.InvalidArgument, "agent id")
		_, err = srv.Deregister(ctx, &pb.DeregisterRequest{AgentId: id})
		wantGRPCCode(t, err, codes.InvalidArgument, "agent id")
		_, err = srv.ReportTaskResult(ctx, &pb.TaskResult{AgentId: id})
		wantGRPCCode(t, err, codes.InvalidArgument, "agent id")
		wantGRPCCode(t, srv.WatchPeers(&pb.WatchPeersRequest{AgentId: id}, nil), codes.InvalidArgument, "agent id")
		wantGRPCCode(t, srv.WatchTasks(&pb.WatchTasksRequest{AgentId: id}, nil), codes.InvalidArgument, "agent id")
		wantGRPCCode(t, srv.WatchExternalChecks(&pb.WatchExternalChecksRequest{AgentId: id}, nil), codes.InvalidArgument, "agent id")
	}
	// An id at the bound is not refused for its length: an unknown agent is NotFound.
	_, err := srv.Heartbeat(ctx, &pb.HeartbeatRequest{AgentId: strings.Repeat("a", maxAgentIDLen)})
	wantGRPCCode(t, err, codes.NotFound, "")
}

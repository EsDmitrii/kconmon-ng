package proto_test

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/controller"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
)

func TestTaskRequestM3ShapeRoundTripsWithoutNewFields(t *testing.T) {
	m3 := &pb.TaskRequest{
		TaskId:    "t-1",
		CheckType: "tcp",
		Target: &pb.AgentMeta{
			Id:       "a-1",
			NodeName: "node-a",
			PodName:  "kconmon-abc",
			PodIp:    "10.0.0.7",
			Zone:     "z1",
			Labels:   map[string]string{"role": "worker"},
		},
		Plane: "pod",
	}

	first, err := proto.Marshal(m3)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded pb.TaskRequest
	if err = proto.Unmarshal(first, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.GetExternalTarget() != nil {
		t.Fatal("external_target materialized out of an M3-shaped message")
	}
	if len(decoded.GetTarget().GetCapabilities()) != 0 {
		t.Fatalf("capabilities materialized out of an M3-shaped message: %v",
			decoded.GetTarget().GetCapabilities())
	}

	second, err := proto.Marshal(&decoded)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("round trip changed the wire bytes:\n first=%x\nsecond=%x", first, second)
	}

	// Field 5 of TaskRequest (external_target, wire type 2) would appear as tag byte 0x2a.
	if got, want := proto.Size(m3), len(first); got != want {
		t.Fatalf("proto.Size disagrees with marshal length: %d != %d", got, want)
	}
}

// TestOldAgentMetaUnmarshalsWithEmptyCapabilities proves the other direction of the same guarantee;
// an old agent can never accidentally advertise a capability.
func TestOldAgentMetaUnmarshalsWithEmptyCapabilities(t *testing.T) {
	old := &pb.AgentMeta{Id: "a-1", NodeName: "node-a", Zone: "z1"}
	raw, err := proto.Marshal(old)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded pb.AgentMeta
	if err := proto.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := decoded.GetCapabilities(); len(got) != 0 {
		t.Fatalf("expected no capabilities, got %v", got)
	}
}

// TestTaskRequestBothTargetsSetIsDetectable proves the mutual exclusion the schema deliberately
// does NOT enforce (no oneof -- see kconmon.proto's comment on external_target) is enforceable in
// code.
func TestTaskRequestBothTargetsSetIsDetectable(t *testing.T) {
	malformed := &pb.TaskRequest{
		TaskId:         "t-2",
		CheckType:      "http",
		Target:         &pb.AgentMeta{Id: "a-1", NodeName: "node-a"},
		ExternalTarget: &pb.ExternalTarget{Name: "corp-dns", Kind: "host", Address: "10.66.6.6", Port: 53},
		Plane:          "pod",
	}

	raw, err := proto.Marshal(malformed)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded pb.TaskRequest
	if err := proto.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if decoded.GetTarget() == nil || decoded.GetExternalTarget() == nil {
		t.Fatalf("both-set request lost a side in transit: target=%v external=%v",
			decoded.GetTarget(), decoded.GetExternalTarget())
	}
	if !proto.Equal(malformed, &decoded) {
		t.Fatal("both-set request did not round-trip equal")
	}
}

func TestExistingMessagesSurviveTheWatchExternalChecksAddition(t *testing.T) {
	msgs := []proto.Message{
		&pb.PeerUpdate{
			Type:  pb.PeerUpdate_FULL_SYNC,
			Peers: []*pb.AgentMeta{{Id: "a-1", NodeName: "node-a", Zone: "z1"}},
		},
		&pb.TaskResult{
			TaskId: "t-1", AgentId: "a-1", Success: true, DetailsJson: []byte(`{"ok":true}`),
		},
	}
	for _, m := range msgs {
		raw, err := proto.Marshal(m)
		if err != nil {
			t.Fatalf("marshal %T: %v", m, err)
		}
		clone := m.ProtoReflect().New().Interface()
		if err = proto.Unmarshal(raw, clone); err != nil {
			t.Fatalf("unmarshal %T: %v", m, err)
		}
		again, err := proto.Marshal(clone)
		if err != nil {
			t.Fatalf("re-marshal %T: %v", m, err)
		}
		if !bytes.Equal(raw, again) {
			t.Errorf("%T wire bytes changed across a round trip", m)
		}
		if proto.Size(m) != len(raw) {
			t.Errorf("%T proto.Size disagrees with marshal length", m)
		}
	}
}

// TestExternalCheckAssignmentIsAbsoluteAndTyped pins the new messages' own
// shape: a two-spec assignment round-trips proto.Equal, and check_type/params
// survive as authored.
func TestExternalCheckAssignmentIsAbsoluteAndTyped(t *testing.T) {
	a := &pb.ExternalCheckAssignment{
		Specs: []*pb.ExternalCheckSpec{
			{
				DefinitionId: "d-1",
				Target:       &pb.ExternalTarget{Name: "corp-dns", Kind: "host", Address: "10.66.6.6", Port: 53},
				CheckType:    "tcp",
				IntervalNs:   int64(30 * 1e9),
				TimeoutNs:    int64(5 * 1e9),
				ParamsJson:   []byte(`{}`),
			},
			{DefinitionId: "d-2", CheckType: "icmp"},
		},
	}
	raw, err := proto.Marshal(a)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded pb.ExternalCheckAssignment
	if err = proto.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !proto.Equal(a, &decoded) {
		t.Fatal("assignment did not round-trip equal")
	}
}

// TestOldAgentMetaUnmarshalsWithZeroPorts pins the 2.4.0 port contract: an AgentMeta from an agent
// older than http_port/udp_port/metrics_port decodes with all three at zero, which every reader
// treats as "not reported, fall back to my own port" (the pre-2.4 fleet-wide contract).
func TestOldAgentMetaUnmarshalsWithZeroPorts(t *testing.T) {
	old := &pb.AgentMeta{Id: "a-1", NodeName: "node-a", PodIp: "10.0.0.7", Zone: "z1"}
	raw, err := proto.Marshal(old)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Fields 8/9/10 (varint) would appear as tag bytes 0x40, 0x48, 0x50; a pre-2.4 encoder never
	// writes them and a zero-valued proto3 scalar must not materialize them either.
	for _, tag := range []byte{0x40, 0x48, 0x50} {
		if bytes.IndexByte(raw, tag) >= 0 {
			t.Fatalf("port field tag %#x present in a message that carries no ports: %x", tag, raw)
		}
	}

	var decoded pb.AgentMeta
	if err = proto.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if h, u, m := decoded.GetHttpPort(), decoded.GetUdpPort(), decoded.GetMetricsPort(); h != 0 || u != 0 || m != 0 {
		t.Fatalf("ports materialized out of a pre-2.4 AgentMeta: http=%d udp=%d metrics=%d", h, u, m)
	}
}

// TestAgentMetaPortsSurviveTheWire is the other direction: a 2.4.0 agent's ports arrive intact and
// re-encode byte-identically, so a controller can forward them in peer lists without loss.
func TestAgentMetaPortsSurviveTheWire(t *testing.T) {
	m := &pb.AgentMeta{
		Id: "a-1", NodeName: "node-a", PodIp: "10.0.0.7", Zone: "z1",
		HttpPort: 18080, UdpPort: 19090, MetricsPort: 19091,
	}
	raw, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded pb.AgentMeta
	if err = proto.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !proto.Equal(m, &decoded) {
		t.Fatalf("ports did not round-trip equal: got http=%d udp=%d metrics=%d",
			decoded.GetHttpPort(), decoded.GetUdpPort(), decoded.GetMetricsPort())
	}
	again, err := proto.Marshal(&decoded)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	if !bytes.Equal(raw, again) {
		t.Fatalf("round trip changed the wire bytes:\n first=%x\nsecond=%x", raw, again)
	}
}

// TestOldTopologyChangedUnmarshalsWithoutLabels pins the Time Machine side of 2.4.0: a
// TopologyChanged from a controller older than the labels field decodes with no labels, so a
// consumer sees "unknown" rather than an invented empty label set.
func TestOldTopologyChangedUnmarshalsWithoutLabels(t *testing.T) {
	old := &pb.TopologyChanged{
		Reason:   "agent_registered",
		NodeName: "node-a",
		AgentId:  "a-1",
		Zone:     "z1",
	}
	raw, err := proto.Marshal(old)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Field 5 of TopologyChanged (labels, wire type 2) would appear as tag byte 0x2a.
	if bytes.IndexByte(raw, 0x2a) >= 0 {
		t.Fatalf("labels tag present in a message that carries no labels: %x", raw)
	}

	var decoded pb.TopologyChanged
	if err = proto.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := decoded.GetLabels(); len(got) != 0 {
		t.Fatalf("expected no labels, got %v", got)
	}

	second, err := proto.Marshal(&decoded)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	if !bytes.Equal(raw, second) {
		t.Fatalf("round trip changed the wire bytes:\n first=%x\nsecond=%x", raw, second)
	}
}

// TestPresenceFieldsKeepTheirWireNumbers pins the 3.0 presence fields to the numbers agents and
// controllers of other builds were compiled against; a renumbering would make a mixed fleet read a
// pod UID as some other field.
func TestPresenceFieldsKeepTheirWireNumbers(t *testing.T) {
	msgs := pb.File_kconmon_proto.Messages()
	for _, c := range []struct {
		msg, field protoreflect.Name
		num        protoreflect.FieldNumber
		kind       protoreflect.Kind
	}{
		{"AgentMeta", "pod_uid", 11, protoreflect.StringKind},
		{"AgentMeta", "lost", 12, protoreflect.BoolKind},
		{"DeregisterRequest", "pod_uid", 2, protoreflect.StringKind},
	} {
		f := msgs.ByName(c.msg).Fields().ByName(c.field)
		if f == nil {
			t.Errorf("%s.%s is missing", c.msg, c.field)
			continue
		}
		if f.Number() != c.num || f.Kind() != c.kind || f.IsList() || f.IsMap() {
			t.Errorf("%s.%s is field %d of kind %v (list=%v map=%v), want singular %v field %d",
				c.msg, c.field, f.Number(), f.Kind(), f.IsList(), f.IsMap(), c.kind, c.num)
		}
	}
}

/*
pre30 is the wire schema of a 2.x agent or controller: kconmon.proto minus the 3.0 presence fields.
Encoding and decoding through it is what an older binary does, so the mixed-fleet tests below do not
rest on proto3 leaving zero scalars off the wire.
*/
func pre30(t *testing.T) protoreflect.FileDescriptor {
	t.Helper()
	added := map[string][]string{
		"AgentMeta":         {"pod_uid", "lost"},
		"DeregisterRequest": {"pod_uid"},
	}
	fdp := protodesc.ToFileDescriptorProto(pb.File_kconmon_proto)
	removed := 0
	for _, m := range fdp.GetMessageType() {
		before := len(m.GetField())
		m.Field = slices.DeleteFunc(m.Field, func(f *descriptorpb.FieldDescriptorProto) bool {
			return slices.Contains(added[m.GetName()], f.GetName())
		})
		removed += before - len(m.GetField())
	}
	// Otherwise a renamed field leaves the "old" schema equal to the new one and every test passes.
	if removed != 3 {
		t.Fatalf("pre-3.0 schema dropped %d fields, want the 3 presence fields", removed)
	}
	fd, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatalf("building the pre-3.0 schema: %v", err)
	}
	return fd
}

// encodePre30 writes the JSON-described message the way a 2.x binary would; the JSON names only
// fields the old schema has, or it fails.
func encodePre30(t *testing.T, name protoreflect.Name, js string) []byte {
	t.Helper()
	old := dynamicpb.NewMessage(pre30(t).Messages().ByName(name))
	if err := protojson.Unmarshal([]byte(js), old); err != nil {
		t.Fatalf("pre-3.0 %s from %s: %v", name, js, err)
	}
	raw, err := proto.Marshal(old)
	if err != nil {
		t.Fatalf("marshal pre-3.0 %s: %v", name, err)
	}
	return raw
}

/*
TestPre30AgentRegistersWithoutPodUID: during a rolling upgrade the agents still on a 2.x image send
no pod_uid and a Deregister with the agent id only. The 3.0 controller has to take both, or every
node not yet rolled drops out of the mesh until its pod is replaced.
*/
func TestPre30AgentRegistersWithoutPodUID(t *testing.T) {
	raw := encodePre30(t, "RegisterRequest", `{"agent": {
		"id": "worker-3-kconmon-ng-agent-x7c9k", "nodeName": "worker-3", "podName": "kconmon-ng-agent-x7c9k",
		"podIp": "10.42.0.17", "zone": "zone-b", "capabilities": ["plane:tcp"],
		"httpPort": 8080, "udpPort": 9090, "metricsPort": 9091}}`)
	var req pb.RegisterRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if uid := req.GetAgent().GetPodUid(); uid != "" {
		t.Fatalf("pod_uid %q materialized out of a 2.x registration", uid)
	}

	reg := controller.NewRegistry(30 * time.Second)
	srv := controller.NewGRPCServer(reg, metrics.NewPrometheusMetrics("test_compat", prometheus.NewRegistry()),
		false, nil, false)
	ctx := context.Background()
	resp, err := srv.Register(ctx, &req)
	if err != nil {
		t.Fatalf("the controller refused a 2.x agent without pod_uid: %v", err)
	}
	if got := reg.GetAll(); len(got) != 1 || got[0].ID != resp.GetAgentId() || got[0].NodeName != "worker-3" {
		t.Fatalf("registry after a 2.x registration = %+v, want worker-3 under id %q", got, resp.GetAgentId())
	}

	raw = encodePre30(t, "DeregisterRequest", `{"agentId": "`+resp.GetAgentId()+`"}`)
	var dereg pb.DeregisterRequest
	if err = proto.Unmarshal(raw, &dereg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, err = srv.Deregister(ctx, &dereg); err != nil {
		t.Fatalf("the controller refused a 2.x Deregister without pod_uid: %v", err)
	}
	if got := reg.GetAll(); len(got) != 0 {
		t.Fatalf("a 2.x Deregister left %+v in the registry", got)
	}
}

// TestPre30FullSyncHasNoLostPeer: a 2.x controller never sets lost, so a 3.0 agent behind it reads
// every peer as an ordinary one, which is the 2.x behaviour.
func TestPre30FullSyncHasNoLostPeer(t *testing.T) {
	raw := encodePre30(t, "PeerUpdate", `{"type": "FULL_SYNC", "peers": [
		{"id": "a-1", "nodeName": "node-a", "podIp": "10.0.0.7", "zone": "z1", "httpPort": 8080, "udpPort": 9090},
		{"id": "a-2", "nodeName": "node-b", "podIp": "10.0.0.8"}],
		"fleetEchoes": [{"address": "10.0.0.7", "port": 9090}]}`)
	var u pb.PeerUpdate
	if err := proto.Unmarshal(raw, &u); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(u.GetPeers()) != 2 {
		t.Fatalf("decoded %d peers, want 2", len(u.GetPeers()))
	}
	for _, p := range u.GetPeers() {
		if p.GetLost() || p.GetPodUid() != "" {
			t.Errorf("peer %s from a 2.x controller decoded with lost=%v pod_uid=%q", p.GetId(), p.GetLost(), p.GetPodUid())
		}
	}
}

/*
TestPre30PeersSkipThePresenceFields is the other direction: a 2.x controller registers and
deregisters a 3.0 agent as before, and a 2.x agent reads a lost peer in a 3.0 FULL_SYNC as an ordinary
one and keeps probing it, which is what 3.0 asks of its own agents too.
*/
func TestPre30PeersSkipThePresenceFields(t *testing.T) {
	fd := pre30(t)
	for _, c := range []struct {
		name     string
		msg, old proto.Message // old: the same message without the presence fields
	}{
		{
			"RegisterRequest",
			&pb.RegisterRequest{Agent: &pb.AgentMeta{
				Id: "worker-3-kconmon-ng-agent-x7c9k", NodeName: "worker-3", PodIp: "10.42.0.17",
				PodUid: "4b0e2c3a-8d0f-4c43-9a8e-0c6f1d2a7b55", HttpPort: 8080,
			}},
			&pb.RegisterRequest{Agent: &pb.AgentMeta{
				Id: "worker-3-kconmon-ng-agent-x7c9k", NodeName: "worker-3", PodIp: "10.42.0.17", HttpPort: 8080,
			}},
		},
		{
			"PeerUpdate",
			&pb.PeerUpdate{Type: pb.PeerUpdate_FULL_SYNC, Peers: []*pb.AgentMeta{
				{Id: "a-1", NodeName: "node-a", PodIp: "10.0.0.7", PodUid: "uid-a"},
				{Id: "a-2", NodeName: "node-b", PodIp: "10.0.0.8", PodUid: "uid-b", Lost: true, UdpPort: 9090},
			}},
			&pb.PeerUpdate{Type: pb.PeerUpdate_FULL_SYNC, Peers: []*pb.AgentMeta{
				{Id: "a-1", NodeName: "node-a", PodIp: "10.0.0.7"},
				{Id: "a-2", NodeName: "node-b", PodIp: "10.0.0.8", UdpPort: 9090},
			}},
		},
		{
			"DeregisterRequest",
			&pb.DeregisterRequest{AgentId: "worker-3-kconmon-ng-agent-x7c9k", PodUid: "4b0e2c3a-8d0f-4c43-9a8e-0c6f1d2a7b55"},
			&pb.DeregisterRequest{AgentId: "worker-3-kconmon-ng-agent-x7c9k"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			raw, err := proto.Marshal(c.msg)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			oldRaw, err := proto.Marshal(c.old)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if len(raw) <= len(oldRaw) {
				t.Fatalf("the presence fields never reached the wire (%d bytes vs %d without them)", len(raw), len(oldRaw))
			}

			md := fd.Messages().ByName(protoreflect.Name(c.name))
			got, want := dynamicpb.NewMessage(md), dynamicpb.NewMessage(md)
			// Unknown fields are what a 2.x binary skips; kept, they would fail proto.Equal.
			if err = (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, got); err != nil {
				t.Fatalf("a 2.x binary cannot decode the 3.0 %s: %v", c.name, err)
			}
			if err = proto.Unmarshal(oldRaw, want); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !proto.Equal(got, want) {
				t.Fatalf("a 2.x binary read the 3.0 %s as\n%v\nwant\n%v", c.name, got, want)
			}
		})
	}
}

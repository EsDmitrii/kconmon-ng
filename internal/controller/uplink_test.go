package controller

import (
	"context"
	"testing"
	"time"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestUplinkAddress(t *testing.T) {
	for in, want := range map[string]string{
		"":                    "",
		"213.133.96.127":      "213.133.96.127",
		"::ffff:10.0.0.1":     "10.0.0.1",
		"2a01:4f8:0:a::1":     "2a01:4f8:0:a::1",
		"fe80::1%eth0":        "",
		"0.0.0.0":             "",
		"router.example":      "",
		"213.133.96.127\x00x": "",
	} {
		if got := uplinkAddress(in); got != want {
			t.Errorf("uplinkAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

// The registration carries the node address and the gateway; peer lists relay both; a value that
// is not an address is dropped without refusing the agent.
func TestRegisterRelaysHostIPAndUplinkGateway(t *testing.T) {
	srv, reg := newTestGRPCServer()
	srv.nodeAddresses = func(node string) []string {
		if node == "n10" {
			return []string{"138.199.240.10"}
		}
		return nil
	}
	if _, err := srv.Register(context.Background(), &pb.RegisterRequest{Agent: &pb.AgentMeta{
		Id: "n10-a", NodeName: "n10", PodIp: "10.0.0.10", HostIp: "138.199.240.10", UplinkGateway: "213.133.96.127",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Register(context.Background(), &pb.RegisterRequest{Agent: &pb.AgentMeta{
		Id: "n08-a", NodeName: "n08", PodIp: "10.0.0.8", HostIp: "not-an-ip", UplinkGateway: "fe80::1%eth0",
	}}); err != nil {
		t.Fatalf("an unparseable advisory address refused the agent: %v", err)
	}
	n10, _ := reg.GetByNodeName("n10")
	n08, _ := reg.GetByNodeName("n08")
	if n10.HostIP != "138.199.240.10" || n10.UplinkGateway != "213.133.96.127" {
		t.Fatalf("n10 stored as %+v", n10)
	}
	if n08.HostIP != "" || n08.UplinkGateway != "" {
		t.Fatalf("n08 stored as %+v", n08)
	}
	p := peerToProto(n10)
	if p.GetHostIp() != "138.199.240.10" || p.GetUplinkGateway() != "213.133.96.127" {
		t.Fatalf("peer list entry %+v", p)
	}
}

// A heartbeat with a new gateway reaches the registry and rebuilds the peer lists once; the same
// gateway again changes nothing; no topology event is published for it.
func TestHeartbeatUpdatesTheGatewayAndRebroadcasts(t *testing.T) {
	srv, reg := newTestGRPCServer()
	reg.Register(model.AgentInfo{ID: "n10-a", NodeName: "n10", PodIP: "10.0.0.10"})
	var changes []TopologyChange
	reg.OnChange(func(_ []model.AgentInfo, c TopologyChange) { changes = append(changes, c) })

	beat := func(gw string) {
		t.Helper()
		if _, err := srv.Heartbeat(context.Background(), &pb.HeartbeatRequest{AgentId: "n10-a", UplinkGateway: gw}); err != nil {
			t.Fatal(err)
		}
	}
	beat("213.133.96.127")
	beat("213.133.96.127")
	if len(changes) != 1 || changes[0].Reason != reasonUplinkGatewayUpdated {
		t.Fatalf("changes %+v, want one gateway update", changes)
	}
	if ev := changes[0].Events(); len(ev) != 0 {
		t.Fatalf("a gateway update published topology events %v", ev)
	}
	if a, _ := reg.GetByNodeName("n10"); a.UplinkGateway != "213.133.96.127" {
		t.Fatalf("stored %q", a.UplinkGateway)
	}
	// An agent whose uplink checker was switched off reports none.
	beat("")
	if a, _ := reg.GetByNodeName("n10"); a.UplinkGateway != "" || len(changes) != 2 {
		t.Fatalf("after an empty report: %q, %d changes", a.UplinkGateway, len(changes))
	}
	// An agent older than the field sends none on every beat: nothing changes, nothing is sent.
	beat("")
	if len(changes) != 2 {
		t.Fatalf("%d changes after a repeated empty report", len(changes))
	}
}

// The reverse trace takes its segments from the gateways the agents reported and aims at the
// node address the agent registered, before the node object's.
func TestReverseTraceReadsTheUplinkRegistrations(t *testing.T) {
	ts := newTraceServer(t, nil)
	reg := ts.srv.registry
	reg.UpdateUplinkGateway("n1/agent-1", "203.0.113.1")
	reg.UpdateUplinkGateway("n2/agent-2", "203.0.113.1")
	reg.UpdateUplinkGateway("n3/agent-3", "198.51.100.1")
	a, _ := reg.Get("n1/agent-1")
	a.HostIP = "138.199.240.1"
	ts.srv.nodeAddresses = func(string) []string { return []string{"192.0.2.1", a.HostIP} }
	reg.Register(a)
	rep := testTraceReport("gw-1", "n1", "gateway", time.Now().UTC())
	if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep)); err != nil {
		t.Fatal(err)
	}
	if len(ts.dispatch) != 1 || ts.dispatch[0].agent != "n3/agent-3" {
		t.Fatalf("dispatches %+v, want n3 (n2 shares n1's gateway)", ts.dispatch)
	}
	if got := ts.dispatch[0].spec.GetDestinationAddress(); got != "138.199.240.1" {
		t.Fatalf("reverse trace toward %q, want the registered host_ip", got)
	}
}

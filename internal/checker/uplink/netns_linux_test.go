//go:build linux && uplinknetns

package uplink

import (
	"bufio"
	"context"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// TestNetns is the real-kernel half of the uplink checker's tests. testdata/netns/run.sh builds a pod
// behind a node behind two routers in network namespaces and runs this test as uid 65532 with no
// capabilities, once per case, describing it in the environment:
//
//	UPLINK_HOST_NETWORK   true: the test runs in the node's namespace (route discovery)
//	UPLINK_HOST_IPS       the node's addresses, as status.hostIPs
//	UPLINK_ANCHOR         the anchor's address
//	UPLINK_WANT_GATEWAY   the gateway discovery must find
//	UPLINK_WANT_STATE     ok or socket_denied for every target
//	UPLINK_ROUNDS         rounds to run (default 1)
//	UPLINK_LOSS           the loss in percent on the node's uplink; checked against the gateway's counts
func TestNetns(t *testing.T) {
	if os.Getenv("UPLINK_WANT_GATEWAY") == "" {
		t.Skip("run by testdata/netns/run.sh")
	}
	if capEff(t) != 0 {
		t.Fatal("the test must run without capabilities")
	}
	env := Env{HostNetwork: os.Getenv("UPLINK_HOST_NETWORK") == "true", HostIPs: ParseHostIPs(os.Getenv("UPLINK_HOST_IPS"))}
	anchor := netip.MustParseAddr(os.Getenv("UPLINK_ANCHOR"))
	c := New(Config{Interval: 5 * time.Second, Packets: 10, PacketGap: 20 * time.Millisecond, ProbeTimeout: time.Second,
		Discovery: DiscoveryAuto, Anchors: []Anchor{{Name: "b", Address: anchor}}}, env)
	rounds := 1
	if s := os.Getenv("UPLINK_ROUNDS"); s != "" {
		rounds, _ = strconv.Atoi(s)
	}
	wantState := os.Getenv("UPLINK_WANT_STATE")
	var sent, received int
	for i := range rounds {
		r := c.Check(context.Background(), checker.Target{})
		d := r.Details.(*model.UplinkDetails)
		for _, tg := range d.Targets {
			if i == 0 {
				t.Logf("%s %s %s via %s: state %s, %d/%d", tg.Kind, tg.Name, tg.Address, tg.Discovery, tg.State, tg.Received, tg.Sent)
			}
			if tg.State != wantState {
				t.Fatalf("round %d: %s state %s, want %s", i, tg.Name, tg.State, wantState)
			}
			if wantState == model.UplinkStateOK && (!tg.Counted || tg.Sent != 10) {
				t.Fatalf("round %d: %s not counted: %+v", i, tg.Name, tg)
			}
			if tg.Kind == model.UplinkKindGateway {
				sent += tg.Sent
				received += tg.Received
			}
		}
	}
	want := os.Getenv("UPLINK_WANT_GATEWAY")
	if c.Gateway() != want {
		t.Fatalf("discovered gateway %q (%s), want %s", c.Gateway(), c.Discovery(), want)
	}
	if wantState != model.UplinkStateOK {
		return
	}
	loss := 0.0
	if sent > 0 {
		loss = 100 * float64(sent-received) / float64(sent)
	}
	t.Logf("gateway: %d of %d lost (%.1f%%) over %d rounds", sent-received, sent, loss, rounds)
	if s := os.Getenv("UPLINK_LOSS"); s != "" {
		want, _ := strconv.ParseFloat(s, 64)
		// Binomial at 200 echoes: +-3.5 standard deviations of a 20% loss is about +-10 points.
		if loss < want-10 || loss > want+10 {
			t.Fatalf("gateway loss %.1f%%, want %v%% +- 10", loss, want)
		}
	} else if received != sent {
		t.Fatalf("gateway lost %d of %d on a clean path", sent-received, sent)
	}
}

func TestNetnsRouteLookup(t *testing.T) {
	want := os.Getenv("UPLINK_ROUTE_GATEWAY")
	if want == "" {
		t.Skip("run by testdata/netns/run.sh")
	}
	gw, err := routeGateway(netip.MustParseAddr(os.Getenv("UPLINK_ANCHOR")))
	if err != nil || gw.String() != want {
		t.Fatalf("route gateway %v %v, want %s", gw, err, want)
	}
	// An address on the node's own link has no gateway.
	if gw, err := routeGateway(netip.MustParseAddr(os.Getenv("UPLINK_ON_LINK"))); err != nil || gw.IsValid() {
		t.Fatalf("on-link route %v %v, want no gateway", gw, err)
	}
}

func capEff(t *testing.T) uint64 {
	t.Helper()
	f, err := os.Open("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "CapEff:"); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatal("no CapEff")
	return 0
}

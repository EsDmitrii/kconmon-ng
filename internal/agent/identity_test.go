package agent

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/controller"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
)

// clearPodEnv blanks the Downward API variables so a test describes a bare
// host regardless of what the developer's shell carries.
func clearPodEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KCONMON_NG_POD_NAME", "")
	t.Setenv("KCONMON_NG_POD_IP", "")
	t.Setenv("KCONMON_NG_POD_UID", "")
}

// A bare host has no Downward API: nodeName and podName fall back to the
// hostname, and the absence of a pod name marks the agent external.
func TestResolveIdentityBareHostFallsBackToHostname(t *testing.T) {
	clearPodEnv(t)
	cfg := config.DefaultConfig()
	cfg.Agent.AdvertiseAddress = "192.0.2.10"
	cfg.Agent.Zone = "dc-east"

	info, err := resolveIdentity(cfg)
	if err != nil {
		t.Fatalf("resolveIdentity: %v", err)
	}

	host, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname: %v", err)
	}
	if info.NodeName != host {
		t.Errorf("NodeName = %q, want hostname %q", info.NodeName, host)
	}
	if info.PodName != host {
		t.Errorf("PodName = %q, want hostname fallback %q", info.PodName, host)
	}
	if want := host + "-" + host; info.ID != want {
		t.Errorf("ID = %q, want %q", info.ID, want)
	}
	if info.PodIP != "192.0.2.10" {
		t.Errorf("PodIP = %q, want the configured advertise address", info.PodIP)
	}
	if info.Zone != "dc-east" {
		t.Errorf("Zone = %q, want dc-east", info.Zone)
	}
	if info.Labels[model.LabelExternal] != "true" {
		t.Errorf("labels = %v, want %s=true on an agent without a pod name", info.Labels, model.LabelExternal)
	}
	if info.PodUID != "" {
		t.Errorf("PodUID = %q on a bare host, want empty", info.PodUID)
	}
}

// In-cluster nothing may change: the Downward API env keeps filling the pod
// identity and no external marker appears.
func TestResolveIdentityInClusterKeepsPodIdentity(t *testing.T) {
	t.Setenv("KCONMON_NG_POD_NAME", "kconmon-ng-agent-x7c9k")
	t.Setenv("KCONMON_NG_POD_IP", "10.42.0.17")
	t.Setenv("KCONMON_NG_POD_UID", "4b0e2c3a-8d0f-4c43-9a8e-0c6f1d2a7b55")
	t.Setenv("KCONMON_NG_HOST_NETWORK", "")
	cfg := config.DefaultConfig()
	cfg.Agent.NodeName = "worker-3" // the loader put KCONMON_NG_NODE_NAME here
	cfg.Agent.Zone = "zone-b"

	info, err := resolveIdentity(cfg)
	if err != nil {
		t.Fatalf("resolveIdentity: %v", err)
	}
	if info.NodeName != "worker-3" {
		t.Errorf("NodeName = %q, want worker-3", info.NodeName)
	}
	if info.PodName != "kconmon-ng-agent-x7c9k" {
		t.Errorf("PodName = %q, want the pod env value", info.PodName)
	}
	if info.ID != "worker-3-kconmon-ng-agent-x7c9k" {
		t.Errorf("ID = %q, want node-pod", info.ID)
	}
	if info.PodIP != "10.42.0.17" {
		t.Errorf("PodIP = %q, want the Downward API pod IP", info.PodIP)
	}
	if info.PodUID != "4b0e2c3a-8d0f-4c43-9a8e-0c6f1d2a7b55" {
		t.Errorf("PodUID = %q, want the Downward API pod UID", info.PodUID)
	}
	if _, marked := info.Labels[model.LabelExternal]; marked {
		t.Errorf("an in-pod agent must not carry the external marker, got labels %v", info.Labels)
	}
	if _, marked := info.Labels[model.LabelHostNetwork]; marked {
		t.Errorf("a pod-network agent must not carry the host-network marker, got labels %v", info.Labels)
	}
}

// The UID names the Pod that KCONMON_NG_POD_NAME names, so an agent without a pod name is external
// and asserts no pod, whatever its environment carries.
func TestResolveIdentityDropsAPodUIDWithoutAPodName(t *testing.T) {
	clearPodEnv(t)
	t.Setenv("KCONMON_NG_POD_UID", "4b0e2c3a-8d0f-4c43-9a8e-0c6f1d2a7b55")
	cfg := config.DefaultConfig()
	cfg.Agent.AdvertiseAddress = "192.0.2.10"

	info, err := resolveIdentity(cfg)
	if err != nil {
		t.Fatalf("resolveIdentity: %v", err)
	}
	if info.Labels[model.LabelExternal] != "true" {
		t.Fatalf("labels = %v, want the external marker without a pod name", info.Labels)
	}
	if info.PodUID != "" {
		t.Errorf("PodUID = %q on an external agent, want empty", info.PodUID)
	}
}

// The chart sets KCONMON_NG_HOST_NETWORK=true under agent.hostNetwork; the
// agent turns it into the host-network label and nothing else changes.
func TestResolveIdentityHostNetworkEnvSetsLabel(t *testing.T) {
	t.Setenv("KCONMON_NG_POD_NAME", "kconmon-ng-agent-x7c9k")
	t.Setenv("KCONMON_NG_POD_IP", "10.0.1.7")
	t.Setenv("KCONMON_NG_HOST_NETWORK", "true")
	cfg := config.DefaultConfig()
	cfg.Agent.NodeName = "worker-3"

	info, err := resolveIdentity(cfg)
	if err != nil {
		t.Fatalf("resolveIdentity: %v", err)
	}
	if info.Labels[model.LabelHostNetwork] != "true" {
		t.Errorf("labels = %v, want %s=true when KCONMON_NG_HOST_NETWORK=true", info.Labels, model.LabelHostNetwork)
	}
	if _, marked := info.Labels[model.LabelExternal]; marked {
		t.Errorf("a host-network pod is still in-cluster and must not carry the external marker, got %v", info.Labels)
	}
	if info.PodIP != "10.0.1.7" {
		t.Errorf("PodIP = %q, want the Downward API value (the chart points it at status.hostIP)", info.PodIP)
	}
}

// Precedence for the advertise address: explicit config, then the Downward API
// pod IP, then outbound-interface autodetect — and every failure names a fix.
func TestResolveAdvertiseAddressPrecedence(t *testing.T) {
	// A loopback listener gives autodetect a real destination; UDP dial sends
	// nothing, so nothing needs to answer.
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	loopbackController := pc.LocalAddr().String()

	tests := []struct {
		name           string
		configAddress  string
		podIPEnv       string
		controllerAddr string
		want           string
		wantErr        string
	}{
		{
			name:          "explicit config wins over the pod IP env",
			configAddress: "192.0.2.10",
			podIPEnv:      "10.42.0.17",
			want:          "192.0.2.10",
		},
		{
			name:     "pod IP env fills an empty config",
			podIPEnv: "10.42.0.17",
			want:     "10.42.0.17",
		},
		{
			// Peers would dial 127.0.0.1 and reach their own agent: a false-healthy pair.
			name:           "autodetect over a loopback route is refused",
			controllerAddr: loopbackController,
			wantErr:        "advertiseAddress",
		},
		{
			name:     "loopback pod IP env is refused",
			podIPEnv: "127.0.0.1",
			wantErr:  "KCONMON_NG_POD_IP",
		},
		{
			name:     "unspecified pod IP env is refused",
			podIPEnv: "::",
			wantErr:  "KCONMON_NG_POD_IP",
		},
		{
			name:    "nothing available is a clear error",
			wantErr: "advertise",
		},
		{
			name:     "malformed pod IP env is refused, not forwarded to the controller",
			podIPEnv: "not-an-ip",
			wantErr:  "KCONMON_NG_POD_IP",
		},
		{
			name:          "config address with a port is refused",
			configAddress: "192.0.2.10:8080",
			wantErr:       "advertiseAddress",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KCONMON_NG_POD_IP", tt.podIPEnv)
			cfg := config.DefaultConfig()
			cfg.Agent.AdvertiseAddress = tt.configAddress
			cfg.ControllerAddress = tt.controllerAddr

			got, err := resolveAdvertiseAddress(cfg)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("want an error containing %q, got address %q", tt.wantErr, got)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %q does not mention %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveAdvertiseAddress: %v", err)
			}
			if got != tt.want {
				t.Errorf("address = %q, want %q", got, tt.want)
			}
			if net.ParseIP(got) == nil {
				t.Errorf("address %q is not an IP literal; the controller would reject it", got)
			}
		})
	}
}

// routedControllerAddress is a controller address whose route leaves through a real interface: UDP
// autodetect only asks the kernel for the source address, so nothing has to listen there.
func routedControllerAddress(t *testing.T) string {
	t.Helper()
	const addr = "192.0.2.1:9443" // TEST-NET-1
	var d net.Dialer
	conn, err := d.DialContext(context.Background(), "udp", addr)
	if err != nil {
		t.Skipf("no route off this host to autodetect from: %v", err)
	}
	_ = conn.Close()
	return addr
}

func TestAutodetectAdvertisesTheRouteSourceAddress(t *testing.T) {
	clearPodEnv(t)
	cfg := config.DefaultConfig()
	cfg.ControllerAddress = routedControllerAddress(t)

	got, err := resolveAdvertiseAddress(cfg)
	if err != nil {
		t.Fatalf("resolveAdvertiseAddress: %v", err)
	}
	ip := net.ParseIP(got)
	if ip == nil || config.UnreachableAdvertiseAddress(ip) != "" {
		t.Fatalf("autodetect advertised %q, want an address peers can reach", got)
	}
}

/*
M6-1's contract: the server side needs NO changes for external agents. A registration built from
hostname identity, an autodetected address and an explicit zone must pass the UNMODIFIED controller
validate path (validateAgentMeta) — this test registers against the real controller gRPC server, so
any future server-side tightening that would break bare-host agents fails here first.
*/
func TestHostIdentityRegistersAgainstUnmodifiedController(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var lc net.ListenConfig
	lis, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	reg := controller.NewRegistry(30 * time.Second)
	m := metrics.NewPrometheusMetrics("test_host_identity", prometheus.NewRegistry())
	srv := controller.NewGRPCServer(reg, m, false, nil, false)
	gs := grpc.NewServer()
	srv.RegisterService(gs)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	// A bare host: no Downward API env at all, only a controller address and a zone.
	// The address is autodetected over a real route, since a loopback one is refused; the client
	// then dials the loopback listener.
	clearPodEnv(t)
	cfg := config.DefaultConfig()
	cfg.ControllerAddress = routedControllerAddress(t)
	cfg.Agent.Zone = "dc-east"

	info, err := resolveIdentity(cfg)
	if err != nil {
		t.Fatalf("resolveIdentity on a bare host: %v", err)
	}
	advertiseListenerPorts(&info, cfg)
	if info.Labels[model.LabelExternal] != "true" {
		t.Errorf("a bare-host identity must claim the external marker, labels: %v", info.Labels)
	}

	client, err := NewGRPCClient(lis.Addr().String(), ClientSecurity{})
	if err != nil {
		t.Fatalf("NewGRPCClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	_, resolvedZone, err := client.Register(ctx, info, checker.PeerPorts{HTTP: info.HTTPPort, UDP: info.UDPPort})
	if err != nil {
		t.Fatalf("the unmodified controller rejected a host-identity registration: %v", err)
	}
	if resolvedZone != "dc-east" {
		t.Errorf("controller resolved zone %q, want the asserted dc-east", resolvedZone)
	}

	all := reg.GetAll()
	if len(all) != 1 {
		t.Fatalf("registry holds %d agents, want 1", len(all))
	}
	got := all[0]
	if net.ParseIP(got.PodIP) == nil {
		t.Errorf("registered address %q is not an IP literal", got.PodIP)
	}
	// The registry's external marker is the listener's call (the gateway sets it), not the agent's
	// claim, so it is not asserted over this in-cluster listener.
	if got.Zone != "dc-east" {
		t.Errorf("registered zone = %q, want dc-east", got.Zone)
	}
	// The listener ports land in the registry as configured (2.4.0): this is what lets a peer dial a
	// bare host on ITS ports instead of assuming the whole fleet shares one set.
	if got.HTTPPort != cfg.HTTPPort || got.UDPPort != cfg.GRPCPort || got.MetricsPort != cfg.MetricsPort {
		t.Errorf("registry ports http/udp/metrics = %d/%d/%d, want the config's %d/%d/%d",
			got.HTTPPort, got.UDPPort, got.MetricsPort, cfg.HTTPPort, cfg.GRPCPort, cfg.MetricsPort)
	}
}

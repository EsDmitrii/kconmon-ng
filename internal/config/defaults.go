package config

import (
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
)

// DefaultTCPTimeout is 3s, not 1s: 1s is the Linux initial SYN retransmission timeout, so one lost
// SYN failed the probe.
const DefaultTCPTimeout = 3 * time.Second

// DefaultStateConfigMapName is the state ConfigMap of a release named kconmon-ng; the chart always
// passes its own.
const DefaultStateConfigMapName = "kconmon-ng-controller-state"

// DefaultDepartureBound is controller.presence.departureBound's default (owner call 1, 15.11).
const DefaultDepartureBound = 30 * time.Minute

func DefaultConfig() *Config {
	return &Config{
		Mode:               "",
		MetricsPrefix:      "kconmon_ng",
		HTTPPort:           8080,
		MetricsPort:        9091,
		GRPCPort:           9090,
		LogLevel:           "info",
		LogFormat:          "json",
		FailureDomainLabel: "topology.kubernetes.io/zone",
		Agent:              AgentConfig{Flap: AgentFlapConfig{MinBreakRounds: DefaultMinBreakRounds}},
		Checkers: CheckersConfig{
			TCP: TCPCheckerConfig{
				Enabled:  true,
				Interval: 5 * time.Second,
				Timeout:  DefaultTCPTimeout,
			},
			UDP: UDPCheckerConfig{
				Enabled:      true,
				Interval:     5 * time.Second,
				ProbeTimeout: time.Second,
				PacketGap:    20 * time.Millisecond,
				Packets:      5,
			},
			ICMP: ICMPCheckerConfig{
				Enabled:  true,
				Interval: 5 * time.Second,
				Timeout:  1 * time.Second,
			},
			// On by default: a black hole is exactly the failure nobody knows to look for. Two
			// datagrams per peer per minute cost nothing; the bisection only runs on a broken path.
			PMTU: PMTUCheckerConfig{
				Enabled:  true,
				Interval: 60 * time.Second,
				Timeout:  500 * time.Millisecond,
				Size:     0,
			},
			DNS: DNSCheckerConfig{
				Enabled:  true,
				Interval: time.Second,
				Timeout:  900 * time.Millisecond,
				// The loader swaps in the Pod's cluster domain when the config leaves hosts empty.
				Hosts: []string{checker.DefaultDNSHost(checker.DefaultClusterDomain)},
			},
			HTTP: HTTPCheckerConfig{
				Enabled:  false,
				Interval: 30 * time.Second,
				Timeout:  5 * time.Second,
				Targets:  nil,
			},
			MTR: MTRCheckerConfig{
				Cooldown:       60 * time.Second,
				MaxHops:        30,
				Cycles:         200,
				Interval:       time.Second,
				Size:           1000,
				TargetCooldown: 15 * time.Minute,
				MaxConcurrent:  2,
				MaxPerHour:     6,
				Trigger:        MTRTriggerConfig{Window: 60 * time.Second, LostPackets: 3, LossRatio: 0.02},
			},
			// No anchors by default: an adopter's nodes send nothing to public addresses unasked.
			Uplink: UplinkCheckerConfig{
				Enabled:      true,
				Interval:     5 * time.Second,
				Packets:      10,
				PacketGap:    20 * time.Millisecond,
				ProbeTimeout: time.Second,
				Gateway:      UplinkGatewayConfig{Discovery: "auto"},
			},
			// External probing is opt-in and has no default allowlist on purpose.
			External: ExternalCheckerConfig{
				Enabled:      false,
				AllowedCIDRs: nil,
				DeniedCIDRs:  nil,
			},
		},
		Controller: ControllerConfig{
			LeaderElection: true,
			AgentTTL:       30 * time.Second,
			Events:         EventsConfig{Enabled: false},
			// Off by default: enabling the gateway is a deliberate exposure decision, and 9443
			// only pre-picks a port so values files agree on one.
			ExternalGateway: ExternalGatewayConfig{Enabled: false, Port: 9443},
			// On by default: the body is empty until an external agent registers, so it costs an
			// installation without the gateway nothing.
			PrometheusSD:   PrometheusSDConfig{Enabled: true},
			StateConfigMap: StateConfigMapConfig{Name: DefaultStateConfigMapName},
			Presence:       PresenceConfig{DepartureBound: DefaultDepartureBound},
			CallerBinding:  CallerBindingNode,
		},
		// Full mesh by default: sparse is an opt-in for fleets where N*(N-1) pairs stop being
		// affordable.
		Topology: TopologyConfig{
			Mode: TopologyModeFull,
			Sparse: SparseTopologyConfig{
				ProbersPerNode: DefaultProbersPerNode,
				AutoThreshold:  0,
			},
		},
		Observability: ObservabilityConfig{
			OTel: OTelConfig{
				Enabled:  false,
				Endpoint: "",
			},
		},
	}
}

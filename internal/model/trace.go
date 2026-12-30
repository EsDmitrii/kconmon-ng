package model

import "time"

// Trace modes: the socket the trace ran on. UDP is used only where the kernel refuses the ICMP
// datagram socket (ping_group_range excludes the agent's GID).
const (
	TraceModeICMP = "icmp"
	TraceModeUDP  = "udp"
)

// Network modes of the agent that took a trace.
const (
	TraceNetworkHost = "host"
	TraceNetworkPod  = "pod"
)

// TraceReport is one MTR-grade trace as the agent took it: the measurement (mode, cycles, hops with
// mtr's per-hop statistics) plus who took it, toward what, and why. Reports are idempotent by ID.
type TraceReport struct {
	ID           string `json:"id"`
	AgentVersion string `json:"agentVersion,omitempty"`
	SourceNode   string `json:"sourceNode"`
	// SourceAddress is the address the probes left from as the agent knows it (node or pod IP).
	SourceAddress string           `json:"sourceAddress,omitempty"`
	NetworkMode   string           `json:"networkMode"`
	Destination   TraceDestination `json:"destination"`
	Mode          string           `json:"mode"`
	// Size is the probe's IP packet size in bytes, headers included (mtr -s).
	Size int `json:"size"`
	// Cycles is how many cycles ran: fewer than asked when the trace was cut short.
	Cycles   int           `json:"cycles"`
	Interval time.Duration `json:"interval"`
	Start    time.Time     `json:"start"`
	End      time.Time     `json:"end"`
	Trigger  TraceTrigger  `json:"trigger"`
	// Reached says the destination answered at least once.
	Reached bool `json:"reached"`
	// HopsPastNodeSilent marks a pod-network trace whose routers past the node never answered while
	// the destination did: the routers' replies went to an un-SNATed pod IP, so those hops read 100%
	// without being lossy.
	HopsPastNodeSilent bool       `json:"hopsPastNodeSilent,omitempty"`
	Hops               []TraceHop `json:"hops"`
}

// TraceDestination is what was traced: kind gateway, anchor or peer, the anchor's or peer's name,
// and the address the probes went to (a peer's node address, never its pod IP).
type TraceDestination struct {
	Kind    string `json:"kind"`
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

// TraceTrigger is why the trace ran. Kind is gateway, anchor, peer, break or on-demand; LossRatio
// and Window carry the loss that fired it, Detail a signal that is not a loss ratio.
type TraceTrigger struct {
	Kind      string        `json:"kind"`
	Target    string        `json:"target,omitempty"`
	LossRatio float64       `json:"lossRatio,omitempty"`
	Window    time.Duration `json:"window,omitempty"`
	Detail    string        `json:"detail,omitempty"`
	At        time.Time     `json:"at"`
}

// TraceHop is one TTL of a trace with mtr's statistics. Address is empty for a hop that never
// answered; Others lists further addresses that answered at the same TTL (ECMP), in the order seen.
// The RTT fields have mtr's microsecond resolution.
type TraceHop struct {
	Number   int      `json:"number"`
	Address  string   `json:"address,omitempty"`
	Others   []string `json:"others,omitempty"`
	Sent     int      `json:"sent"`
	Received int      `json:"received"`
	// LossRatio is mtr's Loss% over 100: lost over sent, probes still in flight excluded.
	LossRatio float64       `json:"lossRatio"`
	Last      time.Duration `json:"last"`
	Avg       time.Duration `json:"avg"`
	Best      time.Duration `json:"best"`
	Worst     time.Duration `json:"worst"`
	StDev     time.Duration `json:"stdev"`
}

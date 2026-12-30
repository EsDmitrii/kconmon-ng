package model

import "time"

// Shared vocabulary for agent labels and capabilities, defined once so the agent, the controller,
// the Console and the CLI never disagree on a wire string.
const (
	// LabelExternal marks an agent running outside any Pod; identity.go sets it to "true".
	LabelExternal = "kconmon-ng.io/external"
	// LabelHostNetwork marks an in-cluster agent that runs with hostNetwork and so advertises the
	// node's address rather than a pod IP.
	LabelHostNetwork = "kconmon-ng.io/host-network"
	// CapabilityPlanePrefix prefixes the per-protocol capabilities ("plane:tcp", "plane:udp", ...);
	// an agent advertising none is read as "unknown, all planes", never as unsupported.
	CapabilityPlanePrefix = "plane:"
)

// PresenceGrace is how long the controller lets an agent pod stay unregistered before it counts as
// lost. The agent's longest wait between registration attempts stays inside it, and an attempt that
// meets the old leader's silent pod costs the agent's connect timeout and no wait, so an agent gets
// several fresh connections through the Service before the grace ends.
const PresenceGrace = 30 * time.Second

type AgentInfo struct {
	ID       string            `json:"id"`
	NodeName string            `json:"nodeName"`
	PodName  string            `json:"podName"`
	PodIP    string            `json:"podIP"`
	Zone     string            `json:"zone"`
	Labels   map[string]string `json:"labels,omitempty"`
	// PodUID is the agent pod's UID (AgentMeta.pod_uid); empty for an external agent and for one
	// older than 3.0.0. Never serialized: the controller's topology API is unauthenticated, and a
	// UID is what a Deregister needs to record a departure for that pod.
	PodUID string `json:"-"`
	// Caller is the address the registration came from as the controller saw it; empty for an
	// in-process call. Never serialized, as PodUID: it is what a Deregister of the pod is checked
	// against when the pod watcher cannot say.
	Caller string `json:"-"`
	// Capabilities are the opt-in feature flags this agent build advertised at registration
	// (AgentMeta.capabilities); a pre-M4 agent sends none, and the controller refuses to dispatch
	// anything that needs one rather than sending a field the old agent silently ignores.
	Capabilities []string `json:"capabilities,omitempty"`
	// Listener ports the agent serves peers on, as reported at registration; 0 = unknown (agent
	// older than 2.4.0), in which case a probing peer falls back to its own configured port.
	HTTPPort    int       `json:"httpPort,omitempty"`
	UDPPort     int       `json:"udpPort,omitempty"`
	MetricsPort int       `json:"metricsPort,omitempty"`
	JoinedAt    time.Time `json:"joinedAt"`
	LastSeen    time.Time `json:"lastSeen"`
	// Lost marks a peer the controller lists for a node whose agent pod is there while the agent is
	// silent (AgentMeta.lost); never set on a registration.
	Lost bool `json:"lost,omitempty"`
	// HostIP is the agent's node address (AgentMeta.host_ip); empty from agents older than 3.0.0.
	HostIP string `json:"hostIP,omitempty"`
	// UplinkGateway is the first router past the node as the agent last reported it
	// (AgentMeta.uplink_gateway, HeartbeatRequest.uplink_gateway); empty while undiscovered.
	UplinkGateway string `json:"uplinkGateway,omitempty"`
}

// AgentID is an agent's id from its node and its pod (the hostname off-cluster). The controller
// names a lost agent it never saw register by it, so both sides must build it the same way.
func AgentID(nodeName, podName string) string { return nodeName + "-" + podName }

// IsExternal reports whether the agent registered from outside any Pod (bare host through the
// external gateway), which is exactly the LabelExternal="true" marker identity.go writes.
func (a *AgentInfo) IsExternal() bool {
	return a.Labels[LabelExternal] == "true"
}

type PeerList struct {
	Peers     []AgentInfo `json:"peers"`
	UpdatedAt time.Time   `json:"updatedAt"`
}

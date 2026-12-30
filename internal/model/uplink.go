package model

// CheckUplink is the uplink checker: ICMP bursts to the node's discovered gateway and to the
// configured anchors. Its results feed the uplink series only; it has no peer and no pair verdict.
const CheckUplink CheckType = "uplink"

// Uplink target kinds: the target_kind label of the uplink series.
const (
	UplinkKindGateway = "gateway"
	UplinkKindAnchor  = "anchor"
)

// UplinkGatewayTarget is the target label of the gateway; an anchor may not take this name.
const UplinkGatewayTarget = "gateway"

// Uplink target states: the state label of kconmon_ng_uplink_target_info.
const (
	UplinkStateOK            = "ok"
	UplinkStateUndiscovered  = "undiscovered"
	UplinkStateSocketDenied  = "socket_denied"
	UplinkStateNeverAnswered = "never_answered"
)

// Peer scopes: the peer_scope label of the peer packet counters. near is a peer behind the same
// gateway as this node (its segment), far every other peer, a peer without a known gateway included.
const (
	PeerScopeNear = "near"
	PeerScopeFar  = "far"
)

// UplinkDropLate is the reason of a burst dropped whole because its sends slipped: a starved
// scheduler must not read as packet loss.
const UplinkDropLate = "late"

// UplinkDetails is one round of the uplink checker.
type UplinkDetails struct {
	Targets []UplinkTarget `json:"targets"`
	// Via is every external target this agent probes whose path is known: whether it leaves
	// through the uplink gateway or stays inside the networks the node reaches without it.
	Via []UplinkVia `json:"via,omitempty"`
}

// External target paths: the via label of kconmon_ng_external_target_via.
const (
	UplinkViaGateway = "gateway"
	UplinkViaLocal   = "local"
)

// UplinkVia is one external target's path.
type UplinkVia struct {
	Target string `json:"target"`
	Via    string `json:"via"`
}

// UplinkTarget is one target of a round. Counted is false when nothing of this round may reach the
// packet counters: no burst ran (undiscovered, socket denied), the burst was dropped, or the anchor
// has not answered this agent yet.
type UplinkTarget struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Address   string `json:"address,omitempty"`
	Discovery string `json:"discovery"`
	State     string `json:"state"`
	Counted   bool   `json:"counted"`
	Sent      int    `json:"sent"`
	Received  int    `json:"received"`
	// Dropped names why a burst ran and was thrown away (UplinkDropLate); empty otherwise.
	Dropped string `json:"dropped,omitempty"`
}

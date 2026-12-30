package model

import (
	"net"
	"time"
)

type CheckType string

const (
	CheckTCP  CheckType = "tcp"
	CheckUDP  CheckType = "udp"
	CheckICMP CheckType = "icmp"
	// CheckPMTU is the path-MTU probe: DF-marked UDP datagrams to the peer's echo port, bisected on
	// loss. It answers whether full-size packets cross a pair that small ones already cross.
	CheckPMTU CheckType = "pmtu"
	CheckDNS  CheckType = "dns"
	CheckHTTP CheckType = "http"
	CheckMTR  CheckType = "mtr"
	// CheckExternal is the result type of the CONTINUOUS external checker; it lives here rather than
	// in the checker package because an external result travels the same CheckResult path.
	CheckExternal CheckType = "external"
)

type CheckResult struct {
	Type        CheckType     `json:"type"`
	Success     bool          `json:"success"`
	Source      string        `json:"source"`
	Destination string        `json:"destination"`
	SourceZone  string        `json:"sourceZone"`
	DestZone    string        `json:"destZone"`
	Duration    time.Duration `json:"duration"`
	Error       string        `json:"error,omitempty"`
	Timestamp   time.Time     `json:"timestamp"`
	Details     any           `json:"details,omitempty"`
}

// TCP failure reasons: the closed set TCPDetails.Reason carries, and the reason label of
// tcp_failures_total. The readiness ones come from GET /readyz after a connect that worked.
const (
	TCPReasonTimeout          = "timeout"
	TCPReasonRefused          = "refused"
	TCPReasonReset            = "reset"
	TCPReasonUnreachable      = "unreachable"
	TCPReasonReadinessTimeout = "readiness_timeout"
	TCPReasonReadinessStatus  = "readiness_status"
	TCPReasonOther            = "other"
)

// TCPFailureReasons lists every TCPReason value.
var TCPFailureReasons = [...]string{
	TCPReasonTimeout, TCPReasonRefused, TCPReasonReset, TCPReasonUnreachable,
	TCPReasonReadinessTimeout, TCPReasonReadinessStatus, TCPReasonOther,
}

type TCPDetails struct {
	// ConnectTime is zero when the connect failed: only a completed connect is a measurement, and
	// the time spent giving up is the result's Duration.
	ConnectTime time.Duration `json:"connectTime"`
	TotalTime   time.Duration `json:"totalTime"`
	// Reason is set on a failed probe only.
	Reason string `json:"reason,omitempty"`
}

type UDPDetails struct {
	PacketsSent int           `json:"packetsSent"`
	PacketsRecv int           `json:"packetsRecv"`
	LossRatio   float64       `json:"lossRatio"`
	MeanRTT     time.Duration `json:"meanRtt"`
	Variance    time.Duration `json:"variance"`
	Jitter      time.Duration `json:"jitter"`
}

type ICMPDetails struct {
	RTT       time.Duration `json:"rtt"`
	LossRatio float64       `json:"lossRatio"`
}

// PMTU verdicts: the closed set PMTUDetails.Verdict carries. ok and reduced are successes (full-size
// traffic crosses, or the path says how big it may be); blackhole is the failure the probe exists
// for; unreachable is no verdict at all, because even the small datagram did not come back.
const (
	PMTUVerdictOK          = "ok"
	PMTUVerdictReduced     = "reduced"
	PMTUVerdictBlackhole   = "blackhole"
	PMTUVerdictUnreachable = "unreachable"
)

// PMTUDetails is one path-MTU probe. Sizes are IP-level bytes (IP header, UDP header and payload),
// the number an operator compares with `ip link` output.
type PMTUDetails struct {
	ProbeMTU int    `json:"probeMtu"`
	PathMTU  int    `json:"pathMtu"`
	Verdict  string `json:"verdict"`
	Steps    int    `json:"steps"`
	// Truncated means the bisection hit its time budget: PathMTU is a lower bound, not the answer.
	// With verdict unreachable it means the budget ran out before any size above the 64-byte base
	// crossed, and PathMTU is 0.
	Truncated bool `json:"truncated,omitempty"`
}

type DNSDetails struct {
	Host        string        `json:"host"`
	Resolver    string        `json:"resolver"`
	Duration    time.Duration `json:"duration"`
	ResolvedIPs []net.IP      `json:"resolvedIps,omitempty"`
}

type HTTPDetails struct {
	URL          string `json:"url"`
	Method       string `json:"method"`
	StatusCode   int    `json:"statusCode"`
	BodyMismatch bool   `json:"bodyMismatch,omitempty"`
	// StatusMismatch is the target's own expectStatus being violated. The checker decides it, and
	// nothing downstream re-derives the outcome from the status code.
	StatusMismatch bool          `json:"statusMismatch,omitempty"`
	DNSTime        time.Duration `json:"dnsTime"`
	/* Timed says which phases actually RAN. httptrace fires no TLS callback for a plain-http target
	   and no DNS callback for an IP literal, so those durations stay zero — and observing a zero is
	   reporting a measurement that was never taken (the same rule internal/checker/external.go
	   already states for its tcp probes). */
	DNSTimed    bool          `json:"dnsTimed,omitempty"`
	ConnectTime time.Duration `json:"connectTime"`
	TLSTime     time.Duration `json:"tlsTime"`
	TLSTimed    bool          `json:"tlsTimed,omitempty"`
	TTFBTime    time.Duration `json:"ttfbTime"`
	TTFBTimed   bool          `json:"ttfbTimed,omitempty"`
	TotalTime   time.Duration `json:"totalTime"`
}

// ExternalDenyReason is why the allowlist refused a probe; it is a CLOSED set because it becomes a
// metric label value.
type ExternalDenyReason string

const (
	// ExternalDenyCIDR: the destination resolved to an address the allowlist
	// does not permit, including zone-scoped addresses.
	ExternalDenyCIDR ExternalDenyReason = "cidr"
	// ExternalDenyResolve: the destination could not be turned into an address
	// at all -- resolution failed, returned nothing, or the host was blank.
	ExternalDenyResolve ExternalDenyReason = "resolve"
	// ExternalDenyDisabled: this agent has no allowlist or resolver configured,
	// so external checks are off and every destination is refused.
	ExternalDenyDisabled ExternalDenyReason = "disabled"
)

// ExternalDetails is one target's outcome inside an external CheckResult; name is the ONLY field
// that may ever become a metric label value (see the ExternalTarget comment in
// api/proto/kconmon.proto).
type ExternalDetails struct {
	DefinitionID string    `json:"definitionId,omitempty"`
	Name         string    `json:"name"`
	CheckType    CheckType `json:"checkType"`
	Success      bool      `json:"success"`
	// Denied marks a probe that never happened because the allowlist refused
	// the destination. It is not a network failure and it is counted apart, on
	// external_denied_total rather than external_results_total.
	Denied bool `json:"denied,omitempty"`
	// DenyReason is set only when Denied. It is the closed-set label value of
	// external_denied_total.
	DenyReason  ExternalDenyReason `json:"denyReason,omitempty"`
	Duration    time.Duration      `json:"duration"`
	Error       string             `json:"error,omitempty"`
	StatusCode  int                `json:"statusCode,omitempty"`
	RTT         time.Duration      `json:"rtt,omitempty"`
	LossRatio   float64            `json:"lossRatio,omitempty"`
	ResolvedIPs int                `json:"resolvedIps,omitempty"`
	// NotRun marks a probe that was abandoned before it reached the network -- today only the
	// shutdown path, where a sweep's context dies while targets still wait on the concurrency
	// semaphore. It is neither a success nor a network failure, and recording it as one observed a
	// 0 s sample into the duration histogram, incremented a counter whose Help says "results that
	// reached the network", and (for icmp) published 100% packet loss for a probe that sent none.
	NotRun bool `json:"notRun,omitempty"`
	// Address is the authorised address the probe went to; empty when it never got that far. The
	// uplink checker reads it to tell a target behind the gateway from one inside the networks.
	Address string `json:"address,omitempty"`
}

type MTRHop struct {
	Number   int    `json:"number"`
	IP       string `json:"ip"`
	Hostname string `json:"hostname,omitempty"`
	// RTT is mtr's Avg over the cycles that answered.
	RTT       time.Duration `json:"rtt"`
	LossRatio float64       `json:"lossRatio"`
	// The rest of mtr's per-hop columns. Absent from results of agents before 3.0.
	Sent     int           `json:"sent,omitempty"`
	Received int           `json:"received,omitempty"`
	Last     time.Duration `json:"last,omitempty"`
	Best     time.Duration `json:"best,omitempty"`
	Worst    time.Duration `json:"worst,omitempty"`
	StDev    time.Duration `json:"stdev,omitempty"`
	// Others are further addresses that answered at this TTL (ECMP).
	Others []string `json:"others,omitempty"`
}

type MTRDetails struct {
	Target string   `json:"target"`
	Hops   []MTRHop `json:"hops"`
	/* Reached says the DESTINATION answered — the trace terminated rather than running out of TTLs.
	   Without it a trace that heard nothing at all was indistinguishable from one that walked the
	   whole path: both carried a list of hops, and the caller called both a success. */
	Reached bool `json:"reached"`
	// Mode is the socket the trace ran on (icmp, or udp where the ping socket is denied), Cycles
	// how many cycles ran and Size the probe's IP packet size. Absent before 3.0.
	Mode   string `json:"mode,omitempty"`
	Cycles int    `json:"cycles,omitempty"`
	Size   int    `json:"size,omitempty"`
}

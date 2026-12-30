package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/checker"
	"github.com/fsnotify/fsnotify"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
)

var (
	Version   = "dev"
	Commit    = "unknown"
	BuildDate = "unknown"
)

type Config struct {
	// Mode (KCONMON_NG_MODE) is read by nothing. It still parses so an existing config keeps
	// loading, and validation warns that it is ignored.
	Mode          string `yaml:"mode"`
	MetricsPrefix string `yaml:"metricsPrefix"`
	HTTPPort      int    `yaml:"httpPort"`
	GRPCPort      int    `yaml:"grpcPort"`
	// MetricsPort carries /metrics and the health endpoints on a listener of its own: the controller's
	// httpPort serves an unauthenticated API, and a NetworkPolicy opens ports, not paths, so a separate
	// port is how a scraper gets in without being able to drive the fleet.
	MetricsPort        int              `yaml:"metricsPort"`
	LogLevel           string           `yaml:"logLevel"`
	LogFormat          string           `yaml:"logFormat"`
	FailureDomainLabel string           `yaml:"failureDomainLabel"`
	ControllerAddress  string           `yaml:"controllerAddress"`
	Agent              AgentConfig      `yaml:"agent"`
	Checkers           CheckersConfig   `yaml:"checkers"`
	Controller         ControllerConfig `yaml:"controller"`
	Topology           TopologyConfig   `yaml:"topology"`
	// Observability is read by nothing: no tracer is created. It still parses so an existing config
	// keeps loading, and validation warns when it is set.
	Observability ObservabilityConfig `yaml:"observability"`
}

// The two probe-mesh shapes the controller can plan. Full is the default: every agent probes every
// other.
const (
	TopologyModeFull   = "full"
	TopologyModeSparse = "sparse"
)

// TopologyConfig selects the probe-mesh shape the controller plans. Controller-side only: agents
// just probe whatever peer list they are handed, so this block changes nothing in agent code.
type TopologyConfig struct {
	Mode   string               `yaml:"mode"`
	Sparse SparseTopologyConfig `yaml:"sparse"`
}

// SparseTopologyConfig tunes the sparse plan (see internal/controller/meshplan): hashed permutations
// of the node names, two with probersPerNode/2 successors each up to 4 probers, one ring above.
type SparseTopologyConfig struct {
	// ProbersPerNode is how many nodes each node probes and is probed by; even, 2-16.
	ProbersPerNode int `yaml:"probersPerNode"`
	// AutoThreshold keeps fleets SMALLER than it on full mesh even in sparse mode; 0 disables the
	// floor. Small fleets lose nothing by probing everyone, and full mesh needs no matrix caveats.
	AutoThreshold int `yaml:"autoThreshold"`
	// RingDegree and ZoneChords shaped the 2.x plan. Nothing reads them; they are decoded so that
	// validation can refuse a tuned value instead of dropping it.
	RingDegree removedInt `yaml:"ringDegree"`
	ZoneChords removedInt `yaml:"zoneChords"`
}

// DefaultProbersPerNode is topology.sparse.probersPerNode when the config leaves it out.
const DefaultProbersPerNode = 6

// removedInt is removedDuration for an integer key.
type removedInt struct {
	set   bool
	value int
}

func (d *removedInt) UnmarshalYAML(node *yaml.Node) error {
	if err := node.Decode(&d.value); err != nil {
		return err
	}
	d.set = true
	return nil
}

/*
AgentConfig is the agent's identity: what it asserts about itself at registration. Every key is
optional — in-cluster the chart's Downward API env fills the same values, and on a bare host each
key has a fallback (hostname for nodeName, outbound-interface autodetect for advertiseAddress,
controller-side zone resolution for zone). Identity is resolved once at startup; a hot-reload of
this block takes effect on the next agent restart, because a changed identity is a different agent
to every peer.
*/
type AgentConfig struct {
	// NodeName is the agent's identity in the mesh; empty falls back to os.Hostname().
	NodeName string `yaml:"nodeName"`
	// AdvertiseAddress must be an IP LITERAL: the controller publishes it to every peer as a probe
	// target and rejects anything net.ParseIP refuses (validateAgentMeta). Empty means autodetect.
	AdvertiseAddress string `yaml:"advertiseAddress"`
	// Zone is an explicit assertion that always wins; empty lets the controller resolve the zone
	// from the node's failure-domain label (in-cluster only).
	Zone string `yaml:"zone"`
	// TLS switches the controller connection to the external gateway; an empty block keeps the
	// in-cluster plaintext dial byte-identical.
	TLS AgentTLSConfig `yaml:"tls"`
	// BootstrapTokenFile names a file whose content is sent as a bearer token on every RPC. Validation
	// refuses it unless TLS is on (TLS.InUse): a token over plaintext is published to the network.
	BootstrapTokenFile string `yaml:"bootstrapTokenFile"`
	// Flap is how the agent measures its own breaks (agent_peer_breaks_total).
	Flap AgentFlapConfig `yaml:"flap"`
}

// AgentFlapConfig: a break of this agent's peer probing that lasts MinBreakRounds rounds of the tcp
// checker (icmp while tcp is off) or longer counts in agent_peer_breaks_long_total. Five rounds at the
// default 5s interval put the bar between a 20s break (four rounds) and a 30s one (six).
type AgentFlapConfig struct {
	MinBreakRounds int `yaml:"minBreakRounds"`
}

// DefaultMinBreakRounds is agent.flap.minBreakRounds when the config leaves it out.
const DefaultMinBreakRounds = 5

// AgentTLSConfig is the agent's side of the external gateway: how to verify the controller and,
// when the gateway pins identities, how to prove its own.
type AgentTLSConfig struct {
	// Enabled dials the gateway over TLS with no field below set: the system pool verifies a publicly
	// trusted certificate against the controllerAddress host.
	Enabled bool `yaml:"enabled"`
	// CAFile verifies the gateway's certificate against a private CA; empty means the system pool
	// once TLS is on through Enabled or another field. An empty caFile alone does not turn TLS on.
	CAFile string `yaml:"caFile"`
	// CertFile/KeyFile present a client certificate; both or neither.
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
	// ServerName overrides the hostname verified against the server certificate, for fleets that
	// dial the gateway by IP or through a load balancer.
	ServerName string `yaml:"serverName"`
}

// InUse reports whether the agent dials over TLS: enabled, or any field set. The zero block is the
// plaintext in-cluster dial, unchanged.
func (t AgentTLSConfig) InUse() bool {
	return t.Enabled || t.CAFile != "" || t.CertFile != "" || t.KeyFile != "" || t.ServerName != ""
}

type CheckersConfig struct {
	TCP      TCPCheckerConfig      `yaml:"tcp"`
	UDP      UDPCheckerConfig      `yaml:"udp"`
	ICMP     ICMPCheckerConfig     `yaml:"icmp"`
	PMTU     PMTUCheckerConfig     `yaml:"pmtu"`
	DNS      DNSCheckerConfig      `yaml:"dns"`
	HTTP     HTTPCheckerConfig     `yaml:"http"`
	MTR      MTRCheckerConfig      `yaml:"mtr"`
	External ExternalCheckerConfig `yaml:"external"`
	Uplink   UplinkCheckerConfig   `yaml:"uplink"`
}

type TCPCheckerConfig struct {
	Enabled  bool          `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
	Timeout  time.Duration `yaml:"timeout"`
}

type UDPCheckerConfig struct {
	Enabled  bool          `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
	// ProbeTimeout is the one deadline of a probe's burst, counted from its last send slot.
	ProbeTimeout time.Duration `yaml:"probeTimeout"`
	// PacketGap spaces the burst's packets; 0 sends them back to back.
	PacketGap time.Duration `yaml:"packetGap"`
	Packets   int           `yaml:"packets"`
	// Timeout is the 2.x wait per packet. Nothing reads it; it is decoded so that validation can
	// refuse a tuned value instead of dropping it.
	Timeout removedDuration `yaml:"timeout"`
}

// removedDuration decodes a duration key nothing reads any more and remembers whether the file set
// it, which a bare time.Duration cannot tell from an explicit zero.
type removedDuration struct {
	set   bool
	value time.Duration
}

func (d *removedDuration) UnmarshalYAML(node *yaml.Node) error {
	if err := node.Decode(&d.value); err != nil {
		return err
	}
	d.set = true
	return nil
}

type ICMPCheckerConfig struct {
	Enabled  bool          `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
	Timeout  time.Duration `yaml:"timeout"`
}

// PMTUCheckerConfig drives the path-MTU probe. Size 0 probes at the MTU of the route to the peer (its
// mtu metric, never above the egress device's), which is what the CNI configured for the pod and the
// right question almost always; an explicit size exists for networks that deliberately run below it.
type PMTUCheckerConfig struct {
	Enabled  bool          `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
	Timeout  time.Duration `yaml:"timeout"`
	Size     int           `yaml:"size"`
}

// PMTUMinSize and PMTUMaxSize bound an explicit checkers.pmtu.size: 576 is the datagram every IPv4
// host must accept, 65535 the IPv4 total-length ceiling.
const (
	PMTUMinSize = 576
	PMTUMaxSize = 65535
)

type DNSCheckerConfig struct {
	Enabled   bool          `yaml:"enabled"`
	Interval  time.Duration `yaml:"interval"`
	Timeout   time.Duration `yaml:"timeout"`
	Hosts     []string      `yaml:"hosts"`
	Resolvers []string      `yaml:"resolvers,omitempty"`
	// ClusterDomain builds the default host when hosts is empty; empty reads it from resolv.conf.
	ClusterDomain string `yaml:"clusterDomain,omitempty"`
}

type HTTPCheckerConfig struct {
	Enabled  bool          `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
	Timeout  time.Duration `yaml:"timeout"`
	Targets  []HTTPTarget  `yaml:"targets"`
}

type HTTPTarget struct {
	URL          string `yaml:"url"`
	Method       string `yaml:"method,omitempty"`
	ExpectStatus int    `yaml:"expectStatus,omitempty"`
	BodyPattern  string `yaml:"bodyPattern,omitempty"`
	// InsecureSkipVerify turns certificate verification off for this target only. The default
	// verifies, as the external HTTP checker does, so an expired, misissued or intercepted
	// certificate fails the check instead of counting as healthy https.
	InsecureSkipVerify bool `yaml:"insecureSkipVerify,omitempty"`
}

type MTRCheckerConfig struct {
	Cooldown time.Duration `yaml:"cooldown"`
	MaxHops  int           `yaml:"maxHops"`
	// The episode trace (uplink card 4.3): its shape, the per-target cooldown and the per-node limits.
	Cycles         int              `yaml:"cycles"`
	Interval       time.Duration    `yaml:"interval"`
	Size           int              `yaml:"size"`
	TargetCooldown time.Duration    `yaml:"targetCooldown"`
	MaxConcurrent  int              `yaml:"maxConcurrent"`
	MaxPerHour     int              `yaml:"maxPerHour"`
	Trigger        MTRTriggerConfig `yaml:"trigger"`
}

// MTRTriggerConfig is when a target is lossy enough to trace: at least LostPackets lost and LossRatio
// of those sent within Window.
type MTRTriggerConfig struct {
	Window      time.Duration `yaml:"window"`
	LostPackets int           `yaml:"lostPackets"`
	LossRatio   float64       `yaml:"lossRatio"`
}

// ExternalCheckerConfig gates every probe whose destination is not a peer agent; timeout bounds the
// resolution-and-authorisation step of an external task (DNS lookup plus allowlist check).
type ExternalCheckerConfig struct {
	Enabled      bool          `yaml:"enabled"`
	AllowedCIDRs []string      `yaml:"allowedCidrs"`
	DeniedCIDRs  []string      `yaml:"deniedCidrs"`
	MaxTargets   int           `yaml:"maxTargets"`
	Timeout      time.Duration `yaml:"timeout"`
}

type ControllerConfig struct {
	LeaderElection  bool                  `yaml:"leaderElection"`
	AgentTTL        time.Duration         `yaml:"agentTtl"`
	Events          EventsConfig          `yaml:"events"`
	ExternalGateway ExternalGatewayConfig `yaml:"externalGateway"`
	PrometheusSD    PrometheusSDConfig    `yaml:"prometheusSD"`
	// AgentPodSelector is the label selector of the agent pods in the controller's namespace; empty
	// means no pod watcher. Restart-bound.
	AgentPodSelector string               `yaml:"agentPodSelector"`
	StateConfigMap   StateConfigMapConfig `yaml:"stateConfigMap"`
	Presence         PresenceConfig       `yaml:"presence"`
	// CallerBinding is where an agent's Register and Deregister may come from (CallerBinding*). Env
	// only, restart-bound.
	CallerBinding string `yaml:"callerBinding"`
}

// The values of controller.callerBinding. strict: a pod-network agent's calls come from its pod IPs.
// node: also from its node's status.addresses and spec.podCIDRs, and from an address nothing lists
// as a first use bound to the pod UID (kube-proxy masqueradeAll sends from the node's address, or
// on an overlay from its tunnel address). off: any caller, logged and counted (a mesh sidecar on the
// controller hands every call over from loopback). hostNetwork agents: their node's addresses or a
// first use, in strict and node alike.
const (
	CallerBindingStrict = "strict"
	CallerBindingNode   = "node"
	CallerBindingOff    = "off"
)

// PresenceConfig tunes how the leader reads its agents. Env only (controller-only keys), restart-bound.
type PresenceConfig struct {
	// DepartureBound is how long an acknowledged Deregister keeps an uncordoned node departed; past it
	// the node reads lost. A node cordoned before it went has no bound.
	DepartureBound time.Duration `yaml:"departureBound"`
}

// MinDepartureBound is 20 minutes plus one presence grace: a planned reboot of up to 20 minutes
// (spec 4.1 #2) returns and gets its grace before the bound runs out.
const MinDepartureBound = 20*time.Minute + presenceGrace

// presenceGrace is model.PresenceGrace, which config cannot import.
const presenceGrace = 30 * time.Second

// StateConfigMapConfig names the ConfigMap holding the facts the API cannot give back (a pod that
// left with Deregister, the external agents). The chart creates it; the controller only updates it.
type StateConfigMapConfig struct {
	Name string `yaml:"name"`
}

// PrometheusSDConfig gates GET /api/v1/prometheus/sd on both the API and the metrics listener.
// Off is the opt-out for operators who do not want external hosts' addresses disclosed to
// everything admitted to metricsPort; when off the route answers 404.
type PrometheusSDConfig struct {
	Enabled bool `yaml:"enabled"`
}

/*
ExternalGatewayConfig is a SECOND gRPC listener for agents outside the cluster: same services, same
registry, but TLS with a bearer token — because the in-cluster port is guarded by a NetworkPolicy
and the gateway is guarded by nothing but what is configured here. The in-cluster listener is not
affected by this block in any way.
*/
type ExternalGatewayConfig struct {
	Enabled bool             `yaml:"enabled"`
	Port    int              `yaml:"port"`
	TLS     GatewayTLSConfig `yaml:"tls"`
	// BootstrapTokenFile names the file holding the shared bearer token every external agent must
	// present. Required when the gateway is enabled: without it the gateway would trust network
	// position alone, which is exactly what it exists to not do.
	BootstrapTokenFile string `yaml:"bootstrapTokenFile"`
}

// GatewayTLSConfig is the gateway's certificate material. ClientCAFile is the v1 identity story:
// when set, every caller must present a certificate this CA signed, and the cert's CN/URI SAN is
// pinned to the agent identity in each request (see internal/controller/authn.go). Token-only mode
// (no client CA) authenticates fleet membership but cannot tell agents apart.
type GatewayTLSConfig struct {
	CertFile     string `yaml:"certFile"`
	KeyFile      string `yaml:"keyFile"`
	ClientCAFile string `yaml:"clientCaFile"`
}

// EventsConfig gates the controller's WatchEvents gRPC stream and the
// "events" capability flag on GET /api/v1/version.
type EventsConfig struct {
	Enabled bool `yaml:"enabled"`
}

type ObservabilityConfig struct {
	OTel OTelConfig `yaml:"otel"`
}

type OTelConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Endpoint string `yaml:"endpoint"`
}

type OnChangeFunc func(*Config)

type Loader struct {
	mu  sync.RWMutex
	cfg *Config
	// appliedHash is the sha256 of the file content cfg was built from, so the watcher can tell a
	// real change from a chmod or a rewrite with the same bytes.
	appliedHash [sha256.Size]byte
	filePath    string
	onChange    []OnChangeFunc
	// resolvConf is where the default DNS host's cluster domain is read from; tests point it elsewhere.
	resolvConf string

	// watchMu serialises WatchForChanges and Close, so a restarted watcher never overlaps the old
	// watch goroutine.
	watchMu   sync.Mutex
	watcher   *fsnotify.Watcher
	watchDone chan struct{}
	// target is the event name of the file the config path resolves to, "" when the path is no
	// symlink; targetDir is the extra directory watched for it, "" when it lies in the config
	// directory. The watch goroutine owns both while it runs.
	target    string
	targetDir string
}

// configReloadDebounce folds the burst of events one rewrite produces into a single reload.
const configReloadDebounce = 250 * time.Millisecond

func NewLoader(filePath string) *Loader {
	return &Loader{
		cfg:        DefaultConfig(),
		filePath:   filePath,
		resolvConf: "/etc/resolv.conf",
	}
}

func (l *Loader) Load() error {
	var data []byte
	if l.filePath != "" {
		var err error
		if data, err = os.ReadFile(l.filePath); err != nil {
			return fmt.Errorf("loading config file: %w", err)
		}
	}
	_, err := l.load(data)
	return err
}

// load builds the config from the file content data (nil when there is no file), validates it and
// applies it together with the content hash, so the hash always describes the config in effect. It
// returns the subscribers registered at the moment of the swap.
func (l *Loader) load(data []byte) ([]OnChangeFunc, error) {
	cfg := DefaultConfig()
	// Empty until the file names hosts, so the default below carries this cluster's domain and a name
	// the operator wrote is never rewritten.
	cfg.Checkers.DNS.Hosts = nil

	if data != nil {
		if err := decodeConfig(data, cfg); err != nil {
			return nil, fmt.Errorf("loading config file: %w", err)
		}
	}

	l.loadFromEnv(cfg)
	applyDerivedDefaults(cfg)
	if dns := &cfg.Checkers.DNS; dns.Enabled && len(dns.Hosts) == 0 {
		dns.Hosts = []string{checker.DefaultDNSHost(clusterDomain(dns.ClusterDomain, l.resolvConf))}
	}

	if err := l.validate(cfg); err != nil {
		return nil, fmt.Errorf("validating config: %w", err)
	}
	// Stored lowercase, so Diff does not report a case-only edit as a change.
	cfg.LogLevel = strings.ToLower(cfg.LogLevel)
	cfg.LogFormat = strings.ToLower(cfg.LogFormat)

	l.mu.Lock()
	l.cfg = cfg
	l.appliedHash = sha256.Sum256(data)
	subscribers := slices.Clip(l.onChange)
	l.mu.Unlock()

	return subscribers, nil
}

func (l *Loader) Get() *Config {
	l.mu.RLock()
	defer l.mu.RUnlock()
	c := *l.cfg
	return &c
}

// OnChange registers fn to run on the watch goroutine after every applied reload. The config swap and
// the subscriber snapshot happen under one lock, so a subscriber that registers first and then reads
// Get() cannot miss a reload in between. Close waits for running callbacks: fn must not call Close.
func (l *Loader) OnChange(fn OnChangeFunc) {
	l.mu.Lock()
	l.onChange = append(l.onChange, fn)
	l.mu.Unlock()
}

// WatchForChanges starts the watcher; a second call while it runs is a no-op.
func (l *Loader) WatchForChanges() error {
	if l.filePath == "" {
		return nil
	}
	l.watchMu.Lock()
	defer l.watchMu.Unlock()
	if l.watcher != nil {
		return nil
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("creating watcher: %w", err)
	}

	// The directory is watched, not the file: a rename-replace (editors, ansible, puppet, mv) leaves a
	// file watch on the old inode, and a ConfigMap swaps a ..data symlink only a directory watch sees.
	dir := filepath.Dir(l.filePath)
	if err := watcher.Add(dir); err != nil {
		_ = watcher.Close()
		return fmt.Errorf("watching directory %s: %w", dir, err)
	}
	l.watcher = watcher
	l.watchDone = make(chan struct{})
	l.target, l.targetDir = "", ""
	l.followTarget(watcher)

	go l.watchLoop(watcher, l.watchDone)
	return nil
}

// Close stops the watcher and waits for a reload in flight, OnChange callbacks included.
func (l *Loader) Close() error {
	l.watchMu.Lock()
	defer l.watchMu.Unlock()
	if l.watcher == nil {
		return nil
	}
	err := l.watcher.Close()
	<-l.watchDone
	l.watcher, l.watchDone = nil, nil
	return err
}

func (l *Loader) watchLoop(watcher *fsnotify.Watcher, done chan<- struct{}) {
	defer close(done)
	var debounce <-chan time.Time
	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if l.isConfigEvent(event) {
				debounce = time.After(configReloadDebounce)
			}
		case <-debounce:
			debounce = nil
			l.followTarget(watcher)
			l.reloadIfChanged()
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			slog.Error("config watcher error", "error", err)
		}
	}
}

// followTarget tracks the file the config path resolves to: inotify reports an edit made to it under
// its own name, never the symlink's. A target in another directory needs that directory watched too.
// It re-resolves on every reload because the link can be repointed; an unresolvable path keeps the
// current watch.
func (l *Loader) followTarget(watcher *fsnotify.Watcher) {
	resolved, err := filepath.EvalSymlinks(l.filePath)
	if err != nil {
		return
	}
	target, targetDir := "", ""
	if resolved != filepath.Clean(l.filePath) {
		target = resolved
		if configDir, err := filepath.EvalSymlinks(filepath.Dir(l.filePath)); err == nil && filepath.Dir(resolved) == configDir {
			// fsnotify names events by the watched path, which is the config directory as given.
			target = filepath.Join(filepath.Dir(l.filePath), filepath.Base(resolved))
		} else {
			targetDir = filepath.Dir(resolved)
		}
	}
	if targetDir != l.targetDir {
		if l.targetDir != "" {
			// Already gone when the directory was deleted (a superseded ConfigMap version).
			_ = watcher.Remove(l.targetDir)
		}
		if targetDir != "" {
			if err := watcher.Add(targetDir); err != nil {
				slog.Warn("cannot watch the config symlink target's directory; in-place edits of the target "+
					"are not picked up", "file", l.filePath, "target", target, "error", err)
				target, targetDir = "", ""
			}
		}
	}
	l.target, l.targetDir = target, targetDir
}

// isConfigEvent keeps the events about our file, its symlink target and the ConfigMap symlink swap
// apart from everything else that happens in the watched directories. inotify reports the swap as
// Rename `..data_tmp` + Create `..data`; fsnotify's kqueue backend does not report the rename at all
// and at best a Create of `..data_tmp`, so every `..data*` name counts. A false positive costs one
// read, because the reload compares content first.
func (l *Loader) isConfigEvent(event fsnotify.Event) bool {
	name := filepath.Clean(event.Name)
	return name == filepath.Clean(l.filePath) || (l.target != "" && name == l.target) ||
		strings.HasPrefix(filepath.Base(name), "..data")
}

// reloadIfChanged applies the file when its content differs from what is applied. A missing file
// keeps the current config: a rewrite is often a remove followed by a create. So does an empty one:
// an in-place writer truncates before it writes, and a debounce that expires in between would
// otherwise reset every setting to its default.
func (l *Loader) reloadIfChanged() {
	data, err := os.ReadFile(l.filePath)
	if err != nil {
		slog.Warn("config file unreadable, keeping the current config", "file", l.filePath, "error", err)
		return
	}
	if len(data) == 0 {
		slog.Warn("config file is empty, keeping the current config until it is written", "file", l.filePath)
		return
	}
	l.mu.RLock()
	unchanged := sha256.Sum256(data) == l.appliedHash
	l.mu.RUnlock()
	if unchanged {
		return
	}
	slog.Info("config file changed, reloading", "file", l.filePath)
	subscribers, err := l.load(data)
	if err != nil {
		slog.Error("failed to reload config", "error", err)
		return
	}
	cfg := l.Get()
	for _, fn := range subscribers {
		fn(cfg)
	}
}

// decodeConfig overlays the YAML in data onto cfg. Unknown keys are an error, so a typo cannot
// silently fall back to a default.
func decodeConfig(data []byte, cfg *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		// An empty file (or only comments) yields EOF from Decode; treat it as
		// an empty config so all defaults apply rather than a load failure.
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	// Decode reads one document; a second one would be dropped whole, unknown keys and all. An
	// empty trailing document (a closing `---`) is harmless.
	for {
		var extra yaml.Node
		err := dec.Decode(&extra)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if !isEmptyDocument(&extra) {
			return fmt.Errorf("config file must contain a single YAML document, found another at line %d", extra.Line)
		}
	}
}

func isEmptyDocument(doc *yaml.Node) bool {
	for _, n := range doc.Content {
		if n.Kind != yaml.ScalarNode || n.Tag != "!!null" {
			return false
		}
	}
	return true
}

func (l *Loader) loadFromEnv(cfg *Config) {
	if v := os.Getenv("KCONMON_NG_MODE"); v != "" {
		cfg.Mode = v
	}
	if v := os.Getenv("KCONMON_NG_METRICS_PREFIX"); v != "" {
		cfg.MetricsPrefix = v
	}
	if v := os.Getenv("KCONMON_NG_LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}
	if v := os.Getenv("KCONMON_NG_LOG_FORMAT"); v != "" {
		cfg.LogFormat = v
	}
	if v := os.Getenv("KCONMON_NG_CONTROLLER_ADDRESS"); v != "" {
		cfg.ControllerAddress = v
	}
	if v := os.Getenv("KCONMON_NG_FAILURE_DOMAIN_LABEL"); v != "" {
		cfg.FailureDomainLabel = v
	}
	// Controller-only keys arrive as env: an agent older than 3.0.0 decodes the shared config.yaml
	// strictly and would refuse them there.
	if v := os.Getenv("KCONMON_NG_AGENT_POD_SELECTOR"); v != "" {
		cfg.Controller.AgentPodSelector = v
	}
	if v := os.Getenv("KCONMON_NG_STATE_CONFIGMAP"); v != "" {
		cfg.Controller.StateConfigMap.Name = v
	}
	if v := os.Getenv("KCONMON_NG_CALLER_BINDING"); v != "" {
		cfg.Controller.CallerBinding = v
	}
	if v := os.Getenv("KCONMON_NG_DEPARTURE_BOUND"); v != "" {
		// An unparsable value is refused by validatePresence, not taken as the default.
		d, err := time.ParseDuration(v)
		if err != nil {
			d = -1
		}
		cfg.Controller.Presence.DepartureBound = d
	}
	// The identity block shares its env names with the chart's Downward API injection, so the same
	// ConfigMap can be mounted fleet-wide while each pod still registers as its own node. Env wins
	// over the file for the whole block, decided here and nowhere else.
	if v := os.Getenv("KCONMON_NG_NODE_NAME"); v != "" {
		cfg.Agent.NodeName = v
	}
	if v := os.Getenv("KCONMON_NG_ADVERTISE_ADDRESS"); v != "" {
		cfg.Agent.AdvertiseAddress = v
	}
	if v := os.Getenv("KCONMON_NG_ZONE"); v != "" {
		cfg.Agent.Zone = v
	}
}

// minAgentTTL is two agent heartbeats (the agent beats every 5s): a shorter TTL evicts agents that
// are answering perfectly well.
const minAgentTTL = 10 * time.Second

// metricsPrefixPattern keeps every family a classic Prometheus name that needs no escaping: a dash or
// a dot is rewritten differently by classic and UTF-8 scrapers, and an empty prefix leaves `_tcp_...`.
var metricsPrefixPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)

// maxUDPPackets matches the chart schema.
const maxUDPPackets = 100

// maxMTRHops matches the chart schema.
const maxMTRHops = 64

func (l *Loader) validate(cfg *Config) error {
	if cfg.HTTPPort < 1 || cfg.HTTPPort > 65535 {
		return fmt.Errorf("httpPort must be between 1 and 65535, got %d", cfg.HTTPPort)
	}
	if cfg.GRPCPort < 1 || cfg.GRPCPort > 65535 {
		return fmt.Errorf("grpcPort must be between 1 and 65535, got %d", cfg.GRPCPort)
	}
	if cfg.MetricsPort < 1 || cfg.MetricsPort > 65535 {
		return fmt.Errorf("metricsPort must be between 1 and 65535, got %d", cfg.MetricsPort)
	}
	if cfg.HTTPPort == cfg.GRPCPort {
		return fmt.Errorf("httpPort and grpcPort must be different")
	}
	if cfg.MetricsPort == cfg.HTTPPort || cfg.MetricsPort == cfg.GRPCPort {
		return fmt.Errorf("metricsPort must differ from httpPort and grpcPort (got %d)", cfg.MetricsPort)
	}
	if !metricsPrefixPattern.MatchString(cfg.MetricsPrefix) {
		return fmt.Errorf("metricsPrefix must start with a letter and contain only letters, digits and "+
			"underscores, got %q", cfg.MetricsPrefix)
	}

	if _, ok := logLevels[strings.ToLower(cfg.LogLevel)]; !ok {
		return fmt.Errorf("logLevel must be one of debug, info, warn, error; got %q", cfg.LogLevel)
	}

	validFormats := map[string]bool{"json": true, "text": true}
	if !validFormats[strings.ToLower(cfg.LogFormat)] {
		return fmt.Errorf("logFormat must be one of json, text; got %q", cfg.LogFormat)
	}

	warn := warnLogger(cfg)
	if cfg.Mode != "" {
		warn.Warn("mode (KCONMON_NG_MODE) is ignored: nothing reads it; remove it from the config", "mode", cfg.Mode)
	}
	if cfg.Observability.OTel != (OTelConfig{}) {
		warn.Warn("observability.otel is ignored: no tracer is created; remove it from the config")
	}

	// The controller broadcasts this address to every peer as a probe target and refuses anything
	// net.ParseIP refuses, so a hostname or host:port must fail here, not at registration.
	if a := cfg.Agent.AdvertiseAddress; a != "" {
		ip := net.ParseIP(a)
		if ip == nil {
			return fmt.Errorf("agent.advertiseAddress %q must be an IP literal (no hostname, no port)", a)
		}
		if kind := UnreachableAdvertiseAddress(ip); kind != "" {
			return fmt.Errorf("agent.advertiseAddress %q is %s; peers probe this address, so it must be "+
				"one they can reach from their own hosts", a, kind)
		}
	}

	if err := validateAgentSecurity(&cfg.Agent); err != nil {
		return err
	}
	if r := cfg.Agent.Flap.MinBreakRounds; r < 1 {
		return fmt.Errorf("agent.flap.minBreakRounds must be at least 1, got %d", r)
	}
	if err := validateExternalGateway(cfg); err != nil {
		return err
	}
	if err := validateTopology(warn, cfg.Topology); err != nil {
		return err
	}
	if err := validatePresence(&cfg.Controller); err != nil {
		return err
	}

	// The TTL becomes a ticker period (agentTtl/2 in controller.Run), and time.NewTicker panics on a
	// non-positive one; below two heartbeats the sweep evicts the fleet between beats.
	if cfg.Controller.AgentTTL <= 0 {
		return fmt.Errorf("controller.agentTtl must be > 0, got %v", cfg.Controller.AgentTTL)
	}
	if cfg.Controller.AgentTTL < minAgentTTL {
		return fmt.Errorf("controller.agentTtl (%v) must be at least %v — two agent heartbeats — "+
			"or the sweep evicts the whole fleet between beats", cfg.Controller.AgentTTL, minAgentTTL)
	}

	if p := cfg.Checkers.UDP.Packets; p < 1 || p > maxUDPPackets {
		return fmt.Errorf("checkers.udp.packets must be between 1 and %d, got %d", maxUDPPackets, p)
	}
	if s := cfg.Checkers.PMTU.Size; s != 0 && (s < PMTUMinSize || s > PMTUMaxSize) {
		return fmt.Errorf("checkers.pmtu.size must be 0 (the MTU of the route to the peer) or between %d and %d, got %d",
			PMTUMinSize, PMTUMaxSize, s)
	}
	if h := cfg.Checkers.MTR.MaxHops; h < 1 || h > maxMTRHops {
		return fmt.Errorf("checkers.mtr.maxHops must be between 1 and %d, got %d", maxMTRHops, h)
	}
	if cfg.Checkers.MTR.Cooldown <= 0 {
		return fmt.Errorf("checkers.mtr.cooldown must be > 0, got %v", cfg.Checkers.MTR.Cooldown)
	}
	if err := validateMTRTrace(&cfg.Checkers.MTR); err != nil {
		return err
	}

	if err := validateTCP(cfg.Checkers.TCP); err != nil {
		return err
	}
	if err := validateUDP(warn, cfg.Checkers.UDP); err != nil {
		return err
	}
	if err := validateICMP(cfg.Checkers.ICMP); err != nil {
		return err
	}
	if err := validateUplink(&cfg.Checkers.Uplink); err != nil {
		return err
	}
	if err := validatePMTU(warn, cfg.Checkers.PMTU); err != nil {
		return err
	}
	if cfg.Checkers.DNS.Enabled {
		if err := validateTiming(warn, "dns", cfg.Checkers.DNS.Interval, cfg.Checkers.DNS.Timeout); err != nil {
			return err
		}
		if err := validateDNS(&cfg.Checkers.DNS); err != nil {
			return err
		}
	}
	if cfg.Checkers.HTTP.Enabled {
		if err := validateTiming(warn, "http", cfg.Checkers.HTTP.Interval, cfg.Checkers.HTTP.Timeout); err != nil {
			return err
		}
		if err := validateHTTP(cfg.Checkers.HTTP); err != nil {
			return err
		}
	}
	if err := validateExternal(cfg.Checkers.External); err != nil {
		return err
	}

	return nil
}

/*
UnreachableAdvertiseAddress names the kind of ip when a peer cannot probe this agent at it, and
returns "" otherwise. A peer that dials the unspecified or a loopback address reaches its own agent,
so the pair reads healthy while the advertised host is down; multicast and broadcast name no single
host. Link-local and private addresses stay allowed: they are reachable on the right network.
*/
func UnreachableAdvertiseAddress(ip net.IP) string {
	switch {
	case ip.IsUnspecified():
		return "the unspecified address"
	case ip.IsLoopback():
		return "a loopback address"
	case ip.IsMulticast():
		return "a multicast address"
	case ip.Equal(net.IPv4bcast):
		return "the IPv4 broadcast address"
	}
	return ""
}

// validateAgentSecurity refuses the security half-configurations that would fail (or leak) only at
// runtime: a client cert without its key cannot handshake, and a bearer token over the plaintext
// in-cluster dial is a secret broadcast to anyone on the path.
func validateAgentSecurity(a *AgentConfig) error {
	if (a.TLS.CertFile == "") != (a.TLS.KeyFile == "") {
		return fmt.Errorf("agent.tls.certFile and agent.tls.keyFile must be set together " +
			"(a client certificate without its key cannot authenticate)")
	}
	if a.BootstrapTokenFile != "" && !a.TLS.InUse() {
		return fmt.Errorf("agent.bootstrapTokenFile requires TLS: set agent.tls.enabled (the system trust " +
			"pool), a caFile, a client certificate or a serverName; an empty caFile alone leaves the dial " +
			"plaintext, and a bearer token over plaintext gRPC is readable by anyone on the path")
	}
	return nil
}

// validateExternalGateway enforces that an enabled gateway can actually authenticate someone: a TLS
// server certificate and a bearer token are the floor, the client CA is the optional identity layer.
func validateExternalGateway(cfg *Config) error {
	gw := cfg.Controller.ExternalGateway
	if !gw.Enabled {
		return nil
	}
	if gw.Port < 1 || gw.Port > 65535 {
		return fmt.Errorf("controller.externalGateway.port must be between 1 and 65535, got %d", gw.Port)
	}
	if gw.Port == cfg.HTTPPort || gw.Port == cfg.GRPCPort || gw.Port == cfg.MetricsPort {
		return fmt.Errorf("controller.externalGateway.port (%d) must differ from httpPort, grpcPort and metricsPort",
			gw.Port)
	}
	if gw.TLS.CertFile == "" || gw.TLS.KeyFile == "" {
		return fmt.Errorf("controller.externalGateway.tls.certFile and .keyFile are required when the gateway " +
			"is enabled: the gateway exists to not expose plaintext gRPC outside the cluster")
	}
	if gw.BootstrapTokenFile == "" {
		return fmt.Errorf("controller.externalGateway.bootstrapTokenFile is required when the gateway is " +
			"enabled: without a token the gateway trusts network position alone")
	}
	return nil
}

const (
	// defaultExternalMaxTargets caps operator-defined external targets when the
	// feature is enabled and the operator left maxTargets unset. 100 is far more
	// than any realistic target list and still a bound.
	defaultExternalMaxTargets = 100
	// defaultExternalTimeout bounds resolution-and-authorisation of one external
	// destination when the operator left timeout unset. 10s is generous for a
	// DNS lookup and short enough that a hung resolver cannot pin a task slot.
	defaultExternalTimeout = 10 * time.Second
)

// applyDerivedDefaults fills in values that only make sense once an optional
// block is switched on. Nothing is defaulted while the block is disabled, so a
// disabled block stays byte-identical to what the operator wrote.
func applyDerivedDefaults(cfg *Config) {
	if cfg.Checkers.External.Enabled {
		if cfg.Checkers.External.MaxTargets == 0 {
			cfg.Checkers.External.MaxTargets = defaultExternalMaxTargets
		}
		if cfg.Checkers.External.Timeout == 0 {
			cfg.Checkers.External.Timeout = defaultExternalTimeout
		}
	}
}

/*
clusterDomain is checkers.dns.clusterDomain when set, else the domain behind the "svc.<domain>" entry
the kubelet puts in a ClusterFirst Pod's search list, else cluster.local (a Pod on the node's own
resolv.conf, or no file).
*/
func clusterDomain(configured, resolvConf string) string {
	if d := strings.Trim(configured, "."); d != "" {
		return d
	}
	data, err := os.ReadFile(resolvConf)
	if err != nil {
		return checker.DefaultClusterDomain
	}
	var search []string
	for line := range strings.Lines(string(data)) {
		// The last search line wins, as in the resolver.
		if f := strings.Fields(line); len(f) > 0 && f[0] == "search" {
			search = f[1:]
		}
	}
	for i, s := range search {
		search[i] = strings.TrimSuffix(s, ".")
	}
	// The kubelet writes <namespace>.svc.<domain> svc.<domain> <domain>. Its second entry is read first:
	// in a namespace called svc the first one starts with "svc." too and would give svc.<domain>.
	for i := 1; i < len(search); i++ {
		if d, ok := strings.CutPrefix(search[i], "svc."); ok && d != "" && strings.HasSuffix(search[i-1], "."+search[i]) {
			return d
		}
	}
	for _, s := range search {
		if d, ok := strings.CutPrefix(s, "svc."); ok && d != "" {
			return d
		}
	}
	return checker.DefaultClusterDomain
}

// Bounds of topology.sparse.probersPerNode: the plan takes probersPerNode/2 successors per
// permutation, so the number is even.
const (
	minProbersPerNode = 2
	maxProbersPerNode = 16
)

// sparseLegacyKnob is the 2.5.2 default of the removed topology.sparse.ringDegree and zoneChords, the
// one value an old config may carry.
const sparseLegacyKnob = 2

// validateTopology refuses a sparse block the plan cannot honour. The sparse knobs are only checked in
// sparse mode, so a disabled block stays byte-identical to what the operator wrote; the removed 2.x
// knobs are refused in any mode, since no mode reads them.
func validateTopology(warn *slog.Logger, t TopologyConfig) error {
	for _, k := range []struct {
		key string
		v   removedInt
	}{{"ringDegree", t.Sparse.RingDegree}, {"zoneChords", t.Sparse.ZoneChords}} {
		if !k.v.set {
			continue
		}
		if k.v.value != sparseLegacyKnob {
			return fmt.Errorf("topology.sparse.%s (%d) is removed in 3.0.0: the sparse plan is no longer a ring by node "+
				"name plus zone chords; every node probes topology.sparse.probersPerNode nodes (default %d) picked by "+
				"hashing the node names, and is probed by as many. Set topology.sparse.probersPerNode and "+
				"delete topology.sparse.%s (only the old default, %d, is accepted and ignored)",
				k.key, k.v.value, DefaultProbersPerNode, k.key, sparseLegacyKnob)
		}
		warn.Warn("topology.sparse."+k.key+" is ignored since 3.0.0: the sparse plan is sized by "+
			"topology.sparse.probersPerNode; remove "+k.key+" from the config", "probersPerNode", t.Sparse.ProbersPerNode)
	}
	switch strings.ToLower(t.Mode) {
	case "", TopologyModeFull:
		return nil
	case TopologyModeSparse:
		if p := t.Sparse.ProbersPerNode; p < minProbersPerNode || p > maxProbersPerNode || p%2 != 0 {
			return fmt.Errorf("topology.sparse.probersPerNode must be an even number from %d to %d, got %d",
				minProbersPerNode, maxProbersPerNode, p)
		}
		if t.Sparse.AutoThreshold < 0 {
			return fmt.Errorf("topology.sparse.autoThreshold must be >= 0, got %d", t.Sparse.AutoThreshold)
		}
		return nil
	default:
		return fmt.Errorf("topology.mode must be %q or %q, got %q",
			TopologyModeFull, TopologyModeSparse, t.Mode)
	}
}

func validatePresence(c *ControllerConfig) error {
	if s := c.AgentPodSelector; s != "" {
		sel, err := labels.Parse(s)
		if err != nil {
			return fmt.Errorf("controller.agentPodSelector %q is not a label selector: %w", s, err)
		}
		// An empty selector matches every pod in the namespace, foreign ones included.
		if sel.Empty() {
			return fmt.Errorf("controller.agentPodSelector %q selects every pod in the namespace; name the agent's labels", s)
		}
	}
	if errs := validation.IsDNS1123Subdomain(c.StateConfigMap.Name); len(errs) > 0 {
		return fmt.Errorf("controller.stateConfigMap.name %q is not a ConfigMap name: %s",
			c.StateConfigMap.Name, strings.Join(errs, "; "))
	}
	switch c.CallerBinding {
	case CallerBindingStrict, CallerBindingNode, CallerBindingOff:
	default:
		return fmt.Errorf("controller.callerBinding (KCONMON_NG_CALLER_BINDING) must be %q, %q or %q, got %q",
			CallerBindingStrict, CallerBindingNode, CallerBindingOff, c.CallerBinding)
	}
	if b := c.Presence.DepartureBound; b < MinDepartureBound {
		return fmt.Errorf("controller.presence.departureBound (KCONMON_NG_DEPARTURE_BOUND) must be a duration of at least %v, got %v",
			MinDepartureBound, b)
	}
	return nil
}

// validateExternal fails startup on any external-checks misconfiguration that would otherwise widen
// what the agent may probe.
func validateExternal(e ExternalCheckerConfig) error {
	if !e.Enabled {
		return nil
	}
	if len(e.AllowedCIDRs) == 0 {
		return fmt.Errorf("checkers.external.allowedCidrs must be non-empty when checkers.external.enabled is true " +
			"(an empty list denies everything and is never read as allow-everything)")
	}
	if e.MaxTargets < 0 {
		return fmt.Errorf("checkers.external.maxTargets must be >= 0, got %d", e.MaxTargets)
	}
	if e.Timeout < 0 {
		return fmt.Errorf("checkers.external.timeout must be >= 0, got %v", e.Timeout)
	}
	if e.Timeout > 0 && e.Timeout < minCheckerTimeout {
		return fmt.Errorf("checkers.external.timeout must be 0 (the default) or at least %v, got %v",
			minCheckerTimeout, e.Timeout)
	}
	// Parse through the same constructor the agent enforces with, so a CIDR that
	// would be rejected at probe time is rejected at startup instead.
	if _, err := checker.NewAllowlist(e.AllowedCIDRs, e.DeniedCIDRs); err != nil {
		return fmt.Errorf("checkers.external.%w", err)
	}
	return nil
}

// minCheckerInterval and minCheckerTimeout refuse a unit typo such as 5ns for 5s, which a hot reload
// would otherwise hand to every agent at once; a timeout that short fails every probe.
const (
	minCheckerInterval = 100 * time.Millisecond
	minCheckerTimeout  = time.Millisecond
)

// validateTiming enforces a sane interval and a positive timeout for an enabled checker.
// Timeout >= Interval is intentionally only a warning: probes may be tuned
// tight and the operator may know what they are doing.
func validateTiming(warn *slog.Logger, name string, interval, timeout time.Duration) error {
	if err := validateInterval(name, interval); err != nil {
		return err
	}
	if err := validateTimeout("checkers."+name+".timeout", timeout); err != nil {
		return err
	}
	if timeout >= interval {
		warn.Warn("checker timeout >= interval; probes may overlap or starve",
			"checker", name, "timeout", timeout, "interval", interval)
	}
	return nil
}

func validateInterval(name string, interval time.Duration) error {
	if interval <= 0 {
		return fmt.Errorf("checkers.%s.interval must be > 0 when the checker is enabled, got %v", name, interval)
	}
	if interval < minCheckerInterval {
		return fmt.Errorf("checkers.%s.interval must be at least %v when the checker is enabled, got %v",
			name, minCheckerInterval, interval)
	}
	return nil
}

// validateTimeout checks the deadline at key, its full YAML path.
func validateTimeout(key string, timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("%s must be > 0 when the checker is enabled, got %v", key, timeout)
	}
	if timeout < minCheckerTimeout {
		return fmt.Errorf("%s must be at least %v when the checker is enabled, got %v", key, minCheckerTimeout, timeout)
	}
	return nil
}

// validateTCP refuses a connect deadline that does not end before the next round, as validateUDP
// does for the burst: a probe of a dead peer runs for the whole timeout.
func validateTCP(tcp TCPCheckerConfig) error {
	if !tcp.Enabled {
		return nil
	}
	if err := validateInterval("tcp", tcp.Interval); err != nil {
		return err
	}
	if err := validateTimeout("checkers.tcp.timeout", tcp.Timeout); err != nil {
		return err
	}
	if tcp.Timeout >= tcp.Interval {
		return fmt.Errorf("checkers.tcp.timeout (%v) must be below checkers.tcp.interval (%v): a probe of a dead peer "+
			"would still be running when the next round starts; the timeout defaults to %v since 3.0.0, so an "+
			"interval of %v or less needs an explicit checkers.tcp.timeout", tcp.Timeout, tcp.Interval,
			DefaultTCPTimeout, DefaultTCPTimeout)
	}
	return nil
}

// validateICMP refuses an echo deadline that does not end before the next round, as validateTCP does.
func validateICMP(icmp ICMPCheckerConfig) error {
	if !icmp.Enabled {
		return nil
	}
	if err := validateInterval("icmp", icmp.Interval); err != nil {
		return err
	}
	if err := validateTimeout("checkers.icmp.timeout", icmp.Timeout); err != nil {
		return err
	}
	if icmp.Timeout >= icmp.Interval {
		return fmt.Errorf("checkers.icmp.timeout (%v) must be below checkers.icmp.interval (%v): a probe of a silent peer "+
			"would still be running when the next round starts", icmp.Timeout, icmp.Interval)
	}
	return nil
}

// validatePMTU keeps one probe inside its interval: the checker's own ceiling, not a copy of it, is
// held against the interval, so the two cannot drift.
func validatePMTU(warn *slog.Logger, p PMTUCheckerConfig) error {
	if !p.Enabled {
		return nil
	}
	if err := validateInterval("pmtu", p.Interval); err != nil {
		return err
	}
	if err := validateTimeout("checkers.pmtu.timeout", p.Timeout); err != nil {
		return err
	}
	if ceiling := checker.PMTUMaxProbeDuration(p.Timeout, p.Interval); ceiling >= p.Interval {
		return fmt.Errorf("checkers.pmtu.interval (%v) must be above 4 x checkers.pmtu.timeout (4 x %v): the base and "+
			"full-size datagrams are tried twice each before the search looks at its budget, so a probe of a silent "+
			"peer runs %v and would still be running when the next round starts", p.Interval, p.Timeout, ceiling)
	}
	warnPMTUInterval(warn, p)
	return nil
}

// udpLegacyTimeout is the 2.5.2 default of the removed checkers.udp.timeout, the one value an old
// config may keep: it says nothing the operator chose.
const udpLegacyTimeout = 250 * time.Millisecond

/*
validateUDP refuses a burst that cannot finish inside its interval. packets x packetGap +
probeTimeout bounds how long a probe of a silent peer runs; past the interval the slot it holds
starts the next round late for every other peer.

checkers.udp.timeout changed meaning in 3.0.0 rather than just its name: a tuned value dropped in
silence would leave the agent on the 1s default, so anything but the old default is refused.
*/
func validateUDP(warn *slog.Logger, udp UDPCheckerConfig) error {
	if t := udp.Timeout; t.set {
		if t.value != udpLegacyTimeout {
			return fmt.Errorf("checkers.udp.timeout (%v) is removed in 3.0.0: it was the wait per packet, and a probe now "+
				"sends its packets checkers.udp.packetGap apart (default 20ms) against one deadline, "+
				"checkers.udp.probeTimeout (default 1s); set checkers.udp.probeTimeout and delete checkers.udp.timeout "+
				"(only the old default, %v, is accepted and ignored)", t.value, udpLegacyTimeout)
		}
		warn.Warn("checkers.udp.timeout is ignored since 3.0.0: a probe has one deadline for its burst, "+
			"checkers.udp.probeTimeout; remove timeout from the config", "checker", "udp", "probeTimeout", udp.ProbeTimeout)
	}
	if !udp.Enabled {
		return nil
	}
	if err := validateInterval("udp", udp.Interval); err != nil {
		return err
	}
	if err := validateTimeout("checkers.udp.probeTimeout", udp.ProbeTimeout); err != nil {
		return err
	}
	if udp.PacketGap < 0 {
		return fmt.Errorf("checkers.udp.packetGap must be >= 0 when the checker is enabled, got %v", udp.PacketGap)
	}
	// Saturating: packets x packetGap overflows for an absurd gap.
	burst := time.Duration(math.MaxInt64)
	if udp.PacketGap <= (math.MaxInt64-udp.ProbeTimeout)/time.Duration(udp.Packets) {
		burst = time.Duration(udp.Packets)*udp.PacketGap + udp.ProbeTimeout
	}
	if burst >= udp.Interval {
		return fmt.Errorf("checkers.udp.packets x checkers.udp.packetGap + checkers.udp.probeTimeout (%d x %v + %v) "+
			"must be below checkers.udp.interval (%v): a probe of a silent peer would still be running when the next "+
			"round starts", udp.Packets, udp.PacketGap, udp.ProbeTimeout, udp.Interval)
	}
	return nil
}

const (
	// pmtuAlertWindow is the range PathMTUBlackHole reads (charts/kconmon-ng/templates/_rules_pmtu.tpl).
	pmtuAlertWindow = 10 * time.Minute
	// pmtuFewProbesInterval leaves pmtuAlertWindow three or four probes, and the rule's sustained arm
	// (two failures in 30m, one in the last 10m) goes true and false between them.
	pmtuFewProbesInterval = 3 * time.Minute
)

// warnPMTUInterval warns rather than refuses, so a config that starts today keeps starting.
func warnPMTUInterval(warn *slog.Logger, p PMTUCheckerConfig) {
	if minInterval := checker.PMTUMinInterval(p.Timeout); p.Interval < minInterval {
		warn.Warn("checkers.pmtu.interval is short for its timeout: a black-hole search can run out of "+
			"budget and report no verdict", "checker", "pmtu", "interval", p.Interval, "timeout", p.Timeout,
			"minimum", minInterval)
	}
	switch {
	case p.Interval > pmtuAlertWindow:
		warn.Warn("checkers.pmtu.interval is longer than the window PathMTUBlackHole reads: the alert loses "+
			"its data between probes and its for: keeps resetting", "checker", "pmtu", "interval", p.Interval,
			"window", pmtuAlertWindow)
	case p.Interval >= pmtuFewProbesInterval:
		warn.Warn("checkers.pmtu.interval leaves PathMTUBlackHole a few probes per window: its sustained arm "+
			"catches a black hole on one of several ECMP paths late or intermittently", "checker", "pmtu",
			"interval", p.Interval, "window", pmtuAlertWindow)
	}
}

func validateDNS(dns *DNSCheckerConfig) error {
	if d := dns.ClusterDomain; d != "" {
		if errs := validation.IsDNS1123Subdomain(strings.Trim(d, ".")); len(errs) > 0 {
			return fmt.Errorf("checkers.dns.clusterDomain %q is not a domain name: %s", d, strings.Join(errs, "; "))
		}
	}
	// load has already put the default host into an empty list; this guards a config built in code.
	if len(dns.Hosts) == 0 {
		return fmt.Errorf("checkers.dns.hosts must not be empty when the dns checker is enabled")
	}
	for i, h := range dns.Hosts {
		if strings.TrimSpace(h) == "" {
			return fmt.Errorf("checkers.dns.hosts[%d] must not be empty", i)
		}
	}
	for i, r := range dns.Resolvers {
		if strings.TrimSpace(r) == "" {
			return fmt.Errorf("checkers.dns.resolvers[%d] must not be empty", i)
		}
		// Accept "host", "host:port" and a bare IP, IPv6 included: the checker joins the port onto a
		// bare address (checker.resolverDialAddr), so only a non-IP with a colon needs SplitHostPort.
		if strings.Contains(r, ":") && net.ParseIP(r) == nil {
			host, port, err := net.SplitHostPort(r)
			if err != nil {
				return fmt.Errorf("checkers.dns.resolvers[%d] %q is not a valid host, host:port or IP address: %w",
					i, r, err)
			}
			if host == "" {
				return fmt.Errorf("checkers.dns.resolvers[%d] %q has an empty host", i, r)
			}
			if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
				return fmt.Errorf("checkers.dns.resolvers[%d] %q has an invalid port %q (want 1-65535)", i, r, port)
			}
		}
	}
	return nil
}

// urlScheme is the "scheme://" a URL may start with.
var urlScheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)

// urlMask replaces the masked part of a target URL in validation errors.
const urlMask = "xxxxx"

/*
redactURL masks the password of a target URL, parsed or not: the validation errors are logged at
startup and on a failed reload, and the agent keeps passwords out of its logs. Everything from the
first colon after the scheme to the last @ goes. A malformed URL is exactly what reaches these errors,
so the mask does not trust url.Parse to find the userinfo: a missing scheme or a single slash puts
the credentials in the opaque part or the path, and a #, ? or / left unescaped in a password ends
the authority early.
*/
func redactURL(raw string) string {
	at := strings.LastIndex(raw, "@")
	start := len(urlScheme.FindString(raw))
	if at < start {
		return raw
	}
	colon := strings.Index(raw[start:at], ":")
	if colon < 0 {
		return raw
	}
	return raw[:start+colon+1] + urlMask + raw[at:]
}

// urlParseReason is url.Parse's error without the raw URL it quotes. With a masked part the reason
// comes from the masked URL, since one from inside the mask may quote a password's bytes. When the
// masked URL parses, the fault is in the masked part, which can also be a port and path before an @.
func urlParseReason(raw string, err error) error {
	if redacted := redactURL(raw); redacted != raw {
		if _, err = url.Parse(redacted); err == nil {
			return fmt.Errorf("the fault is inside the part masked as %s (from the first colon after the scheme "+
				"to the last @)", urlMask)
		}
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

func validateHTTP(h HTTPCheckerConfig) error {
	if len(h.Targets) == 0 {
		return fmt.Errorf("checkers.http.targets must not be empty when the http checker is enabled")
	}
	for i, t := range h.Targets {
		if strings.TrimSpace(t.URL) == "" {
			return fmt.Errorf("checkers.http.targets[%d].url must not be empty", i)
		}
		u, err := url.Parse(t.URL)
		if err != nil {
			return fmt.Errorf("checkers.http.targets[%d].url %q is not a valid URL: %w",
				i, redactURL(t.URL), urlParseReason(t.URL, err))
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("checkers.http.targets[%d].url %q must use scheme http or https, got %q",
				i, redactURL(t.URL), u.Scheme)
		}
		if u.Host == "" {
			return fmt.Errorf("checkers.http.targets[%d].url %q must include a host", i, redactURL(t.URL))
		}
		if s := t.ExpectStatus; s != 0 && (s < 100 || s > 599) {
			return fmt.Errorf("checkers.http.targets[%d].expectStatus must be 0 (unset) or between 100 and 599, got %d",
				i, s)
		}
		// The same check the checker's http.NewRequestWithContext applies on every probe. The URL has
		// parsed above, so the method is the only thing it can refuse, and its error would quote it again.
		if t.Method != "" {
			if _, err := http.NewRequestWithContext(context.Background(), t.Method, t.URL, http.NoBody); err != nil {
				return fmt.Errorf("checkers.http.targets[%d].method %q is not a valid HTTP method", i, t.Method)
			}
		}
		// The agent compiles it the same way (buildHTTPTargets); refused here, a typo cannot pass the
		// loader and then fail agent startup or a reload.
		if t.BodyPattern != "" {
			if _, err := regexp.Compile(t.BodyPattern); err != nil {
				return fmt.Errorf("checkers.http.targets[%d].bodyPattern %q is not a valid regular expression: %w",
					i, t.BodyPattern, err)
			}
		}
	}
	return nil
}

// validateMTRTrace bounds the episode trace's keys; the engine caps cycles at what a sequence can hold.
func validateMTRTrace(m *MTRCheckerConfig) error {
	switch {
	case m.Cycles < 1 || m.Cycles > 1000:
		return fmt.Errorf("checkers.mtr.cycles must be between 1 and 1000, got %d", m.Cycles)
	case m.Interval <= 0:
		return fmt.Errorf("checkers.mtr.interval must be > 0, got %v", m.Interval)
	case m.Size < 0 || m.Size > 65000:
		return fmt.Errorf("checkers.mtr.size must be between 0 and 65000, got %d", m.Size)
	case m.TargetCooldown <= 0:
		return fmt.Errorf("checkers.mtr.targetCooldown must be > 0, got %v", m.TargetCooldown)
	case m.MaxConcurrent < 1:
		return fmt.Errorf("checkers.mtr.maxConcurrent must be at least 1, got %d", m.MaxConcurrent)
	case m.MaxPerHour < 1:
		return fmt.Errorf("checkers.mtr.maxPerHour must be at least 1, got %d", m.MaxPerHour)
	case m.Trigger.Window <= 0:
		return fmt.Errorf("checkers.mtr.trigger.window must be > 0, got %v", m.Trigger.Window)
	case m.Trigger.LostPackets < 1:
		return fmt.Errorf("checkers.mtr.trigger.lostPackets must be at least 1, got %d", m.Trigger.LostPackets)
	case m.Trigger.LossRatio <= 0 || m.Trigger.LossRatio > 1:
		return fmt.Errorf("checkers.mtr.trigger.lossRatio must be in (0, 1], got %v", m.Trigger.LossRatio)
	}
	return nil
}

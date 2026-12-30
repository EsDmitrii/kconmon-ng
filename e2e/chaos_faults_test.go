//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fault library of the rules stand: each fault injects, verifies that it bites, and restores, on
// both CNIs. Every fault acts inside the kind node containers (docker exec) or through the API, never
// on the docker host. What reaches what under Cilium decides the mechanisms: its BPF datapath
// redirects pod traffic between the pod's interface and the tunnel device, so the node's FORWARD chain
// never sees it (a FORWARD rule on a pod pair counts no packet and cuts nothing there). Every packet
// between two nodes still crosses the node's eth0, encapsulated (Cilium VXLAN on UDP 8472, Calico IPIP
// as IP protocol 4) or not, so the cuts here match on eth0: by peer node address, or by the
// encapsulation for the pod network alone. Stateful per-pod cuts use a NetworkPolicy, which both CNIs
// enforce. kind's network is dual-stack while the cluster is IPv4: the kubelets and kube-proxy reach
// the API server over IPv6, so a cut of the node or of a zone drops IPv6 too, or the node stays Ready.

const (
	chaosComment   = "kconmon-chaos"
	agentHTTPPort  = 8080
	agentMetrics   = 9091
	agentSelector  = "app.kubernetes.io/component=agent"
	chaosNodeLabel = "kconmon-chaos/node"
	controllerSlot = "kconmon-stand/controller"
	// The PMTU black hole drops datagrams above this IP size, inner header included.
	chaosPMTULimit = 1400
)

// chaosNode is one kind node; its name is also the docker container's.
type chaosNode struct {
	Name         string `json:"name"`
	IP           string `json:"ip"`
	IP6          string `json:"ip6,omitempty"`
	Zone         string `json:"zone"`
	ControlPlane bool   `json:"control_plane,omitempty"`
	Controller   bool   `json:"controller_slot,omitempty"`
}

// chaosAgent is the agent pod on one node.
type chaosAgent struct {
	Pod      string `json:"pod"`
	IP       string `json:"ip"`
	UID      string `json:"uid"`
	Ready    bool   `json:"ready"`
	Restarts int    `json:"restarts"`
	Waiting  string `json:"waiting,omitempty"`
	Labelled bool   `json:"-"`
}

// chaosStand runs commands against one kind stand. Its methods return errors instead of failing a
// test, so goroutines of a running fault can use them.
type chaosStand struct {
	kubeconfig string
	cni        string
	mu         sync.Mutex
	nodes      []chaosNode
	created    time.Time // the control plane node's creation: the cluster's age and identity
	logf       func(format string, args ...any)
}

func runCmd(timeout time.Duration, stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, s)
	}
	return s, nil
}

func (s *chaosStand) kubectl(args ...string) (string, error) {
	return runCmd(90*time.Second, "", "kubectl", append([]string{"--kubeconfig", s.kubeconfig}, args...)...)
}

func (s *chaosStand) apply(manifest string) error {
	_, err := runCmd(90*time.Second, manifest, "kubectl", "--kubeconfig", s.kubeconfig, "apply", "-f", "-")
	return err
}

func (s *chaosStand) docker(args ...string) (string, error) {
	return runCmd(90*time.Second, "", "docker", args...)
}

func (s *chaosStand) nodeSh(node, script string) (string, error) {
	return s.docker("exec", node, "sh", "-c", script)
}

// loadNodes reads the nodes, their addresses and zones from the API.
func (s *chaosStand) loadNodes() error {
	out, err := s.kubectl("get", "nodes", "-o", "json")
	if err != nil {
		return err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				Labels            map[string]string `json:"labels"`
				CreationTimestamp time.Time         `json:"creationTimestamp"`
			} `json:"metadata"`
			Status struct {
				Addresses []struct{ Type, Address string } `json:"addresses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return fmt.Errorf("decode nodes: %w", err)
	}
	var nodes []chaosNode
	var created time.Time
	for _, it := range list.Items {
		n := chaosNode{Name: it.Metadata.Name, Zone: it.Metadata.Labels["topology.kubernetes.io/zone"]}
		_, n.ControlPlane = it.Metadata.Labels["node-role.kubernetes.io/control-plane"]
		if n.ControlPlane {
			created = it.Metadata.CreationTimestamp
		}
		n.Controller = it.Metadata.Labels[controllerSlot] == "true"
		for _, a := range it.Status.Addresses {
			if a.Type == "InternalIP" {
				n.IP = a.Address
			}
		}
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	for i := range nodes {
		// docker's address on its own network; the cluster does not know it.
		if v6, err := s.docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.GlobalIPv6Address}}{{end}}", nodes[i].Name); err == nil {
			nodes[i].IP6 = v6
		}
	}
	s.mu.Lock()
	s.nodes, s.created = nodes, created
	s.mu.Unlock()
	return nil
}

func (s *chaosStand) node(name string) chaosNode {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		if n.Name == name {
			return n
		}
	}
	return chaosNode{Name: name}
}

func (s *chaosStand) allNodes() []chaosNode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.nodes)
}

// observer is the node every reachability check starts from: the control plane, which no fault
// takes down and which runs the metrics stack.
func (s *chaosStand) observer() string {
	for _, n := range s.allNodes() {
		if n.ControlPlane {
			return n.Name
		}
	}
	return ""
}

// plainWorkers are the workers without a controller slot, in name order: the nodes faults take down.
func (s *chaosStand) plainWorkers() []chaosNode {
	var out []chaosNode
	for _, n := range s.allNodes() {
		if !n.ControlPlane && !n.Controller {
			out = append(out, n)
		}
	}
	return out
}

// agents returns the agent pod of every node, by node name.
func (s *chaosStand) agents() (map[string]chaosAgent, error) {
	out, err := s.kubectl("-n", standNamespace, "get", "pods", "-l", agentSelector, "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				UID               string            `json:"uid"`
				Labels            map[string]string `json:"labels"`
				DeletionTimestamp string            `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				NodeName string `json:"nodeName"`
			} `json:"spec"`
			Status struct {
				PodIP             string `json:"podIP"`
				ContainerStatuses []struct {
					Ready        bool `json:"ready"`
					RestartCount int  `json:"restartCount"`
					State        struct {
						Waiting *struct {
							Reason string `json:"reason"`
						} `json:"waiting"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("decode agent pods: %w", err)
	}
	res := map[string]chaosAgent{}
	for _, it := range list.Items {
		if it.Metadata.DeletionTimestamp != "" {
			continue
		}
		a := chaosAgent{Pod: it.Metadata.Name, IP: it.Status.PodIP, UID: it.Metadata.UID,
			Labelled: it.Metadata.Labels[chaosNodeLabel] == it.Spec.NodeName}
		for _, c := range it.Status.ContainerStatuses {
			a.Ready, a.Restarts = c.Ready, c.RestartCount
			if c.State.Waiting != nil {
				a.Waiting = c.State.Waiting.Reason
			}
		}
		res[it.Spec.NodeName] = a
	}
	return res, nil
}

// labelAgents puts kconmon-chaos/node=<node> on every agent pod that lacks it, for the ingress
// fault's NetworkPolicy. Labelled once ahead of the scenarios: Cilium gives a relabelled pod a new
// security identity, which took about 50 s on the stand, and a policy on an existing label applies in
// seconds. It reports whether it labelled anything.
func (s *chaosStand) labelAgents() (bool, error) {
	agents, err := s.agents()
	if err != nil {
		return false, err
	}
	changed := false
	for node, a := range agents {
		if a.Labelled {
			continue
		}
		if _, err := s.kubectl("-n", standNamespace, "label", "pod", a.Pod, chaosNodeLabel+"="+node, "--overwrite"); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// reach is what one HTTP check from inside an agent's network namespace found.
type reach struct {
	Code      int  // HTTP status, 0 for none
	Connected bool // the TCP handshake completed
}

func (r reach) String() string {
	switch {
	case r.Code != 0:
		return strconv.Itoa(r.Code)
	case r.Connected:
		return "connected, no answer"
	default:
		return "no connection"
	}
}

// podReach checks from the agent pod on from to ip's agent HTTP port within 2 s, from inside the
// agent's network namespace, so the packets take the pod datapath as the agent's own probes do.
func (s *chaosStand) podReach(from, ip string) (reach, error) {
	script := fmt.Sprintf(`pid=$(pgrep -f '^kconmon-ng-agent' | head -n 1); [ -n "$pid" ] || { echo noagent; exit 0; }; `+
		`nsenter -t "$pid" -n curl -s -m 2 -o /dev/null -w '%%{http_code} %%{time_connect}' http://%s:%d/readyz; true`, ip, agentHTTPPort)
	return s.curlResult(from, script)
}

// hostReach checks from the node's own network namespace: url's answer within 2 s.
func (s *chaosStand) hostReach(from, url string) (reach, error) {
	return s.curlResult(from, fmt.Sprintf(`curl -sk -m 2 -o /dev/null -w '%%{http_code} %%{time_connect}' %s; true`, url))
}

func (s *chaosStand) curlResult(from, script string) (reach, error) {
	out, err := s.nodeSh(from, script)
	if err != nil {
		return reach{}, err
	}
	if out == "noagent" {
		return reach{}, fmt.Errorf("no agent process on %s", from)
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return reach{}, fmt.Errorf("curl on %s: unexpected output %q", from, out)
	}
	code, _ := strconv.Atoi(f[0])
	tc, _ := strconv.ParseFloat(f[1], 64)
	return reach{Code: code, Connected: tc > 0}, nil
}

// agentMetricsText reads an agent's /metrics from the observer's network namespace.
func (s *chaosStand) agentMetricsText(ip string) (string, error) {
	return s.nodeSh(s.observer(), fmt.Sprintf("curl -s -m 5 http://%s:%d/metrics", ip, agentMetrics))
}

// ipRule is one DROP rule a fault inserted, named by its comment so a cleanup finds it again; V6
// puts it in ip6tables.
type ipRule struct {
	Node  string   `json:"node"`
	V6    bool     `json:"v6,omitempty"`
	Table string   `json:"table"`
	Chain string   `json:"chain"`
	Match []string `json:"match"`
	ID    string   `json:"id"`
}

func (r ipRule) tool() string {
	if r.V6 {
		return "ip6tables"
	}
	return "iptables"
}

func (r ipRule) args(op string) []string {
	a := []string{"exec", r.Node, r.tool(), "-w", "5", "-t", r.Table, op, r.Chain}
	if op == "-I" {
		a = append(a, "1")
	}
	a = append(a, r.Match...)
	return append(a, "-m", "comment", "--comment", r.ID, "-j", "DROP")
}

func (s *chaosStand) addRule(r ipRule) error {
	_, err := s.docker(r.args("-I")...)
	return err
}

func (s *chaosStand) delRule(r ipRule) error {
	_, err := s.docker(r.args("-D")...)
	return err
}

// rulePackets is the packet counter of a rule the fault inserted: proof that its match saw traffic.
func (s *chaosStand) rulePackets(r ipRule) (int64, error) {
	out, err := s.docker("exec", r.Node, r.tool(), "-w", "5", "-t", r.Table, "-L", r.Chain, "-v", "-n", "-x")
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "/* "+r.ID+" */") {
			f := strings.Fields(line)
			if len(f) > 0 {
				return strconv.ParseInt(f[0], 10, 64)
			}
		}
	}
	return 0, fmt.Errorf("rule %s not found on %s", r.ID, r.Node)
}

// saveFields splits one iptables-save rule line into arguments: iptables-save quotes a comment
// that holds ':' (every chaos rule ID) and escapes '"' and '\' inside the quotes.
func saveFields(line string) []string {
	var out []string
	var cur strings.Builder
	inQuote, escaped, started := false, false, false
	for _, r := range line {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case inQuote && r == '\\':
			escaped = true
		case r == '"':
			inQuote = !inQuote
			started = true
		case !inQuote && (r == ' ' || r == '\t'):
			if started {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if started {
		out = append(out, cur.String())
	}
	return out
}

func TestChaosSaveFields(t *testing.T) {
	line := `-A PREROUTING -i eth0 -m comment --comment "kconmon-chaos:hang:kconmon-stand-worker:in" -j DROP`
	want := []string{"-A", "PREROUTING", "-i", "eth0", "-m", "comment", "--comment", "kconmon-chaos:hang:kconmon-stand-worker:in", "-j", "DROP"}
	if got := saveFields(line); !slices.Equal(got, want) {
		t.Errorf("saveFields(%q) = %q, want %q", line, got, want)
	}
	if got := saveFields(`-A X --comment "a \"b\" \\c d" -j DROP`); !slices.Equal(got, []string{"-A", "X", "--comment", `a "b" \c d`, "-j", "DROP"}) {
		t.Errorf("escaped quotes: %q", got)
	}
}

// cleanupRules deletes every rule a fault left behind on any node, whatever run inserted it.
func (s *chaosStand) cleanupRules() []string {
	var done []string
	for _, n := range s.allNodes() {
		for _, tool := range []string{"iptables", "ip6tables"} {
			for _, table := range []string{"raw", "mangle", "filter"} {
				out, err := s.docker("exec", n.Name, tool+"-save", "-t", table)
				if err != nil {
					continue
				}
				for line := range strings.SplitSeq(out, "\n") {
					if !strings.HasPrefix(line, "-A ") || !strings.Contains(line, chaosComment) {
						continue
					}
					args := append([]string{"exec", n.Name, tool, "-w", "5", "-t", table, "-D"}, saveFields(line)[1:]...)
					if _, err := s.docker(args...); err != nil {
						done = append(done, n.Name+": could not delete "+tool+" "+line+": "+err.Error())
					} else {
						done = append(done, n.Name+": "+tool+" "+line)
					}
				}
			}
		}
	}
	return done
}

// encapMatch is the iptables match of the CNI's encapsulation between nodes and the bytes it adds
// to a packet, and innerUDP a u32 test for UDP in the inner IP header.
func (s *chaosStand) encapMatch() (match []string, overhead int, innerUDP string) {
	if s.cni == "calico" {
		// IPIP: outer IPv4 (20) and the inner header right after it; protocol byte 29.
		return []string{"-p", "4"}, 20, "26&0xFF=0x11"
	}
	// VXLAN: outer IPv4 (20), UDP (8), VXLAN (8), inner Ethernet (14); inner protocol byte 59.
	return []string{"-p", "udp", "--dport", "8472"}, 50, "56&0xFF=0x11"
}

// chaosAction and chaosCheck are the fault's log: what it did and what its checks saw.
type chaosAction struct {
	At   time.Time `json:"at"`
	What string    `json:"what"`
	Err  string    `json:"err,omitempty"`
}

type chaosCheck struct {
	At    time.Time `json:"at"`
	Phase string    `json:"phase"`
	OK    bool      `json:"ok"`
	What  string    `json:"what"`
}

// chaosFault is one fault: inject, a check that it bites (repeated until it holds or its budget
// runs out), restore and a check that the stand is back.
type chaosFault struct {
	Kind      string               `json:"kind"`
	Mechanism string               `json:"mechanism"`
	Victims   []string             `json:"victims"`
	Rules     []ipRule             `json:"iptables,omitempty"`
	Actions   []chaosAction        `json:"actions"`
	Checks    []chaosCheck         `json:"checks"`
	Injected  map[string]time.Time `json:"injected_at"`
	Effective time.Time            `json:"effective_at,omitzero"`
	Restored  time.Time            `json:"restored_at,omitzero"`
	Recovered time.Time            `json:"recovered_at,omitzero"`
	Saved     map[string]string    `json:"saved,omitempty"`

	prepare        chaosStep
	lead           time.Duration
	inject         func(s *chaosStand, f *chaosFault) error
	restore        func(s *chaosStand, f *chaosFault) error
	verify         func(s *chaosStand, f *chaosFault) (bool, string)
	verifyRestored func(s *chaosStand, f *chaosFault) (bool, string)
	verifyBudget   time.Duration
	stop           chan struct{}
	wg             sync.WaitGroup
	mu             sync.Mutex
	gone           map[string]bool // rules deleted already, by node/tool/ID
}

func (f *chaosFault) act(what string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := chaosAction{At: time.Now(), What: what}
	if err != nil {
		a.Err = err.Error()
	}
	f.Actions = append(f.Actions, a)
}

func (f *chaosFault) check(phase string, ok bool, what string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Checks = append(f.Checks, chaosCheck{At: time.Now(), Phase: phase, OK: ok, What: what})
}

func (f *chaosFault) injectedAt(node string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Injected == nil {
		f.Injected = map[string]time.Time{}
	}
	f.Injected[node] = at
}

func (f *chaosFault) save(key, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Saved == nil {
		f.Saved = map[string]string{}
	}
	f.Saved[key] = value
}

func (f *chaosFault) saved(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Saved[key]
}

// start is the earliest injection.
func (f *chaosFault) start() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	var t time.Time
	for _, at := range f.Injected {
		if t.IsZero() || at.Before(t) {
			t = at
		}
	}
	return t
}

// eachVictim runs fn for every victim at once, so a multi-node event starts within a few hundred
// milliseconds on all of them.
func eachVictim(victims []string, fn func(node string) error) error {
	var wg sync.WaitGroup
	errs := make([]error, len(victims))
	for i, v := range victims {
		wg.Go(func() { errs[i] = fn(v) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (s *chaosStand) addRules(f *chaosFault, rules []ipRule) error {
	for _, r := range rules {
		err := s.addRule(r)
		f.act(strings.Join(r.args("-I")[2:], " "), err)
		if err != nil {
			return err
		}
		f.mu.Lock()
		f.Rules = append(f.Rules, r)
		f.mu.Unlock()
	}
	return nil
}

func (s *chaosStand) delRules(f *chaosFault, node string) error {
	var errs []error
	f.mu.Lock()
	rules := slices.Clone(f.Rules)
	f.mu.Unlock()
	for _, r := range rules {
		key := r.Node + "/" + r.tool() + "/" + r.ID
		f.mu.Lock()
		gone := f.gone[key]
		f.mu.Unlock()
		if gone || (node != "" && r.Node != node) {
			continue
		}
		pk, perr := s.rulePackets(r)
		if perr == nil {
			f.check("restore", pk > 0, fmt.Sprintf("rule %s on %s matched %d packets", r.ID, r.Node, pk))
		}
		err := s.delRule(r)
		f.act(r.tool()+" -D "+r.ID+" on "+r.Node, err)
		errs = append(errs, err)
		if err == nil {
			f.mu.Lock()
			if f.gone == nil {
				f.gone = map[string]bool{}
			}
			f.gone[key] = true
			f.mu.Unlock()
		}
	}
	return errors.Join(errs...)
}

// isolateRules drop everything that crosses the node's eth0 in either direction: what arrives before
// any other netfilter hook sees it, and what leaves after routing, forwarded or local.
func isolateRules(kind, node string) []ipRule {
	rules := make([]ipRule, 0, 4)
	for _, v6 := range []bool{false, true} {
		id := chaosComment + ":" + kind + ":" + node
		if v6 {
			id += ":v6"
		}
		rules = append(rules,
			ipRule{Node: node, V6: v6, Table: "raw", Chain: "PREROUTING", Match: []string{"-i", "eth0"}, ID: id + ":in"},
			ipRule{Node: node, V6: v6, Table: "mangle", Chain: "POSTROUTING", Match: []string{"-o", "eth0"}, ID: id + ":out"})
	}
	return rules
}

// fromPeer drops everything node receives on eth0 from peer, over both families.
func fromPeer(kind string, node, peer chaosNode) []ipRule {
	id := chaosComment + ":" + kind + ":" + node.Name + ":from:" + peer.Name
	rules := []ipRule{{Node: node.Name, Table: "raw", Chain: "PREROUTING", Match: []string{"-i", "eth0", "-s", peer.IP}, ID: id}}
	if peer.IP6 != "" {
		rules = append(rules, ipRule{Node: node.Name, V6: true, Table: "raw", Chain: "PREROUTING",
			Match: []string{"-i", "eth0", "-s", peer.IP6}, ID: id + ":v6"})
	}
	return rules
}

// apiReach checks from node's own network namespace whether the API server answers at the address
// the kubelet uses (a name that resolves to the control plane's IPv6 address first on kind).
func (s *chaosStand) apiReach(node string) (reach, error) {
	return s.hostReach(node, "https://"+s.observer()+":6443/healthz")
}

// unreachable checks from the observer that none of the victims' agents completes a TCP handshake.
func unreachable(s *chaosStand, f *chaosFault, wantConnect bool) (bool, string) {
	agents, err := s.agents()
	if err != nil {
		return false, err.Error()
	}
	var parts []string
	ok := true
	for _, v := range f.Victims {
		a := agents[v]
		if a.IP == "" {
			return false, "no agent pod IP for " + v
		}
		r, err := s.podReach(s.observer(), a.IP)
		if err != nil {
			return false, err.Error()
		}
		k, err := s.hostReach(s.observer(), fmt.Sprintf("https://%s:10250/healthz", s.node(v).IP))
		if err != nil {
			return false, err.Error()
		}
		parts = append(parts, fmt.Sprintf("%s: agent %s, kubelet %s", v, r, k))
		ok = ok && r.Code == 0 && r.Connected == wantConnect && k.Code == 0
	}
	return ok, "from " + s.observer() + ": " + strings.Join(parts, "; ")
}

// reachable checks from the observer that every victim's agent answers /readyz with 200.
func reachable(s *chaosStand, f *chaosFault) (bool, string) {
	agents, err := s.agents()
	if err != nil {
		return false, err.Error()
	}
	var parts []string
	ok := true
	for _, v := range f.Victims {
		a := agents[v]
		r, err := s.podReach(s.observer(), a.IP)
		if err != nil {
			return false, err.Error()
		}
		parts = append(parts, fmt.Sprintf("%s: %s", v, r))
		ok = ok && r.Code == 200
	}
	return ok, "from " + s.observer() + ": " + strings.Join(parts, "; ")
}

// faultIsolate drops every packet to and from the victims at their eth0: the node is cut off whole,
// its processes keep running (spec 4.1 #12, the simulator's node_isolate).
func faultIsolate(victims ...string) *chaosFault {
	return &chaosFault{
		Kind: "isolate", Victims: victims, Mechanism: "iptables and ip6tables DROP of everything on eth0 (raw PREROUTING in, mangle POSTROUTING out)",
		verifyBudget: time.Minute,
		inject: func(s *chaosStand, f *chaosFault) error {
			return eachVictim(f.Victims, func(v string) error {
				err := s.addRules(f, isolateRules("isolate", v))
				f.injectedAt(v, time.Now())
				return err
			})
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			ok, what := unreachable(s, f, false)
			for _, v := range f.Victims {
				api, err := s.apiReach(v)
				if err != nil {
					return false, err.Error()
				}
				what += fmt.Sprintf("; %s -> API server: %s", v, api)
				ok = ok && api.Code == 0 && !api.Connected
			}
			return ok, what
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			return eachVictim(f.Victims, func(v string) error { return s.delRules(f, v) })
		},
		verifyRestored: reachable,
	}
}

func (s *chaosStand) paused(node string) bool {
	out, err := s.docker("inspect", "-f", "{{.State.Paused}}", node)
	return err == nil && out == "true"
}

// faultPause freezes every process of the victims (docker pause, the cgroup freezer). The kernel is
// not frozen: it still answers pings and completes TCP handshakes, so peers see connects succeed and
// requests time out, as on a node thrashing its memory. The kubelet and the agent stop.
func faultPause(victims ...string) *chaosFault {
	return &chaosFault{
		Kind: "pause", Victims: victims, Mechanism: "docker pause (cgroup freezer; the kernel keeps answering)",
		verifyBudget: time.Minute,
		inject: func(s *chaosStand, f *chaosFault) error {
			return eachVictim(f.Victims, func(v string) error {
				_, err := s.docker("pause", v)
				f.act("docker pause "+v, err)
				f.injectedAt(v, time.Now())
				return err
			})
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			for _, v := range f.Victims {
				if !s.paused(v) {
					return false, v + " is not paused"
				}
			}
			return unreachable(s, f, true)
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			return eachVictim(f.Victims, func(v string) error {
				_, err := s.docker("unpause", v)
				f.act("docker unpause "+v, err)
				return err
			})
		},
		verifyRestored: reachable,
	}
}

// faultHang stops the victims and makes them silent: every packet on eth0 dropped, then every
// process frozen. Nothing answers, as in the simulator's node_hang; it ends as a stall does, with the
// processes resuming where they stopped.
func faultHang(victims ...string) *chaosFault {
	return &chaosFault{
		Kind: "hang", Victims: victims, Mechanism: "iptables and ip6tables DROP of everything on eth0, then docker pause",
		verifyBudget: time.Minute,
		inject: func(s *chaosStand, f *chaosFault) error {
			return eachVictim(f.Victims, func(v string) error {
				err := s.addRules(f, isolateRules("hang", v))
				f.injectedAt(v, time.Now())
				if err != nil {
					return err
				}
				_, err = s.docker("pause", v)
				f.act("docker pause "+v, err)
				return err
			})
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			for _, v := range f.Victims {
				if !s.paused(v) {
					return false, v + " is not paused"
				}
			}
			return unreachable(s, f, false)
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			return eachVictim(f.Victims, func(v string) error {
				_, err := s.docker("unpause", v)
				f.act("docker unpause "+v, err)
				return errors.Join(err, s.delRules(f, v))
			})
		},
		verifyRestored: reachable,
	}
}

// hangNode is faultHang's inject for one node; resume undoes it.
func (s *chaosStand) hangNode(f *chaosFault, v string) error {
	err := s.addRules(f, isolateRules("hang", v))
	f.injectedAt(v, time.Now())
	if err != nil {
		return err
	}
	_, err = s.docker("pause", v)
	f.act("docker pause "+v, err)
	return err
}

func (s *chaosStand) resumeNode(f *chaosFault, v string) error {
	var err error
	if s.paused(v) {
		_, err = s.docker("unpause", v)
		f.act("docker unpause "+v, err)
	}
	return errors.Join(err, s.delRules(f, v))
}

func (f *chaosFault) injected(v string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.Injected[v]
	return ok
}

// faultHangStaggered hangs first, then second after a delay: a cascade of two dead nodes.
func faultHangStaggered(first, second string, delay time.Duration) *chaosFault {
	return &chaosFault{
		Kind: "hang-staggered", Victims: []string{first, second}, verifyBudget: delay + time.Minute,
		Mechanism: fmt.Sprintf("hang (iptables and ip6tables DROP on eth0, then docker pause) of %s, of %s %s later", first, second, delay),
		inject: func(s *chaosStand, f *chaosFault) error {
			err := s.hangNode(f, first)
			f.after(delay, func() { _ = s.hangNode(f, second) })
			return err
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			for _, v := range f.Victims {
				if !s.paused(v) {
					return false, v + " is not paused"
				}
			}
			return unreachable(s, f, false)
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			f.cancelSteps()
			return eachVictim(f.Victims, func(v string) error {
				if !f.injected(v) {
					return nil
				}
				return s.resumeNode(f, v)
			})
		},
		verifyRestored: reachable,
	}
}

// faultHangStall hangs dead for the whole fault and stalled from stallAt for stallFor, after which
// the stalled node resumes where it stopped, as from a long GC pause or a frozen hypervisor.
func faultHangStall(dead, stalled string, stallAt, stallFor time.Duration) *chaosFault {
	return &chaosFault{
		Kind: "hang-stall", Victims: []string{dead, stalled}, verifyBudget: time.Minute,
		Mechanism: fmt.Sprintf("hang (iptables and ip6tables DROP on eth0, then docker pause) of %s; of %s from +%s for %s, then unpause and the rules removed", dead, stalled, stallAt, stallFor),
		inject: func(s *chaosStand, f *chaosFault) error {
			err := s.hangNode(f, dead)
			f.after(stallAt, func() {
				if s.hangNode(f, stalled) != nil {
					return
				}
				one := &chaosFault{Victims: []string{stalled}}
				ok, what := unreachable(s, one, false)
				f.check("stall", ok, what)
			})
			f.after(stallAt+stallFor, func() {
				if !f.injected(stalled) {
					return
				}
				f.save("stall_end", time.Now().UTC().Format(time.RFC3339Nano))
				if s.resumeNode(f, stalled) != nil {
					return
				}
				one := &chaosFault{Victims: []string{stalled}}
				time.Sleep(3 * time.Second)
				ok, what := reachable(s, one)
				f.check("resume", ok, what)
			})
			return err
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			if !s.paused(dead) {
				return false, dead + " is not paused"
			}
			return unreachable(s, &chaosFault{Victims: []string{dead}}, false)
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			f.cancelSteps()
			return eachVictim(f.Victims, func(v string) error {
				if !f.injected(v) {
					return nil
				}
				return s.resumeNode(f, v)
			})
		},
		verifyRestored: reachable,
	}
}

// faultPodNet kills the victim's pod network and leaves its node network alone: the encapsulated
// traffic to and from other nodes is dropped on eth0, so no pod on the node reaches another node's
// pods (the agent loses its controller and its scrape, its peers lose it) while the kubelet still
// talks to the API server over the node addresses (spec 4.1 #11).
func faultPodNet(victim string) *chaosFault {
	return &chaosFault{
		Kind: "podnet", Victims: []string{victim}, verifyBudget: time.Minute,
		inject: func(s *chaosStand, f *chaosFault) error {
			m, _, _ := s.encapMatch()
			f.Mechanism = "iptables DROP of the encapsulation (" + strings.Join(m, " ") + ") on eth0, both ways"
			rules := []ipRule{
				{Node: victim, Table: "raw", Chain: "PREROUTING", Match: append([]string{"-i", "eth0"}, m...), ID: chaosComment + ":podnet:" + victim + ":in"},
				{Node: victim, Table: "raw", Chain: "OUTPUT", Match: append([]string{"-o", "eth0"}, m...), ID: chaosComment + ":podnet:" + victim + ":out"},
			}
			err := s.addRules(f, rules)
			f.injectedAt(victim, time.Now())
			return err
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			agents, err := s.agents()
			if err != nil {
				return false, err.Error()
			}
			in, err1 := s.podReach(s.observer(), agents[victim].IP)
			out, err2 := s.podReach(victim, agents[s.observer()].IP)
			k, err3 := s.hostReach(s.observer(), fmt.Sprintf("https://%s:10250/healthz", s.node(victim).IP))
			if err := errors.Join(err1, err2, err3); err != nil {
				return false, err.Error()
			}
			ok := in.Code == 0 && !in.Connected && out.Code == 0 && !out.Connected && k.Code != 0
			return ok, fmt.Sprintf("%s -> %s agent: %s; %s agent -> %s agent: %s; %s -> %s kubelet: %s", s.observer(), victim, in, victim, s.observer(), out, s.observer(), victim, k)
		},
		restore:        func(s *chaosStand, f *chaosFault) error { return s.delRules(f, victim) },
		verifyRestored: reachable,
	}
}

func yamlList(xs []string) string {
	q := make([]string, 0, len(xs))
	for _, x := range xs {
		q = append(q, strconv.Quote(x))
	}
	return "[" + strings.Join(q, ", ") + "]"
}

func ingressPolicy(victims []string) string {
	return fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: kconmon-chaos-ingress
  namespace: %s
  labels:
    kconmon-chaos: "true"
spec:
  podSelector:
    matchExpressions:
      - {key: %s, operator: In, values: %s}
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
`, standNamespace, chaosNodeLabel, yamlList(victims))
}

// ingressCut checks that no victim's agent takes a connection from the observer's agent while each
// still reaches the observer's.
func ingressCut(s *chaosStand, f *chaosFault) (bool, string) {
	agents, err := s.agents()
	if err != nil {
		return false, err.Error()
	}
	ok := true
	var parts []string
	for _, v := range f.Victims {
		in, err1 := s.podReach(s.observer(), agents[v].IP)
		out, err2 := s.podReach(v, agents[s.observer()].IP)
		if err := errors.Join(err1, err2); err != nil {
			return false, err.Error()
		}
		ok = ok && in.Code == 0 && out.Code == 200
		parts = append(parts, fmt.Sprintf("%s -> %s agent: %s; %s agent -> %s agent: %s", s.observer(), v, in, v, s.observer(), out))
	}
	return ok, strings.Join(parts, "; ")
}

func (s *chaosStand) deleteChaosPolicies(f *chaosFault) error {
	out, err := s.kubectl("-n", standNamespace, "delete", "networkpolicy", "-l", "kconmon-chaos=true", "--ignore-not-found", "-o", "name")
	f.act("kubectl delete NetworkPolicy -l kconmon-chaos=true: "+strings.Join(strings.Fields(out), " "), err)
	return err
}

// faultIngress cuts every new connection into the victims' agents except the scrape from the
// monitoring namespace, with a NetworkPolicy: stateful, so the agents' own probes and their answers,
// their heartbeats and their scrape keep working and they stay registered (spec 4.1 #13).
func faultIngress(victims ...string) *chaosFault {
	return &chaosFault{
		Kind: "ingress", Victims: victims, verifyBudget: 3 * time.Minute,
		Mechanism: "NetworkPolicy: ingress to the victims' agent pods only from namespace monitoring",
		inject: func(s *chaosStand, f *chaosFault) error {
			err := s.apply(ingressPolicy(f.Victims))
			f.act("kubectl apply NetworkPolicy kconmon-chaos-ingress for "+strings.Join(f.Victims, ", "), err)
			now := time.Now()
			for _, v := range f.Victims {
				f.injectedAt(v, now)
			}
			return err
		},
		verify:         ingressCut,
		restore:        func(s *chaosStand, f *chaosFault) error { return s.deleteChaosPolicies(f) },
		verifyRestored: reachable,
	}
}

// killAgent kills the agent process on node without Deregister; the kubelet starts it again in the
// same pod.
func (s *chaosStand) killAgent(f *chaosFault, node string) {
	pid, err := s.agentPID(node)
	if err == nil && pid == 0 {
		err = errors.New("no agent process")
	}
	if err == nil {
		_, err = s.nodeSh(node, fmt.Sprintf("kill -KILL %d", pid))
	}
	f.act(fmt.Sprintf("kill -KILL agent pid %d on %s", pid, node), err)
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		if now, err := s.agentPID(node); err == nil && now != 0 && now != pid {
			f.check("crash", true, fmt.Sprintf("agent on %s running again as pid %d", node, now))
			return
		}
	}
	f.check("crash", false, "agent on "+node+" not running again within 1m")
}

// faultIngressCrash is faultIngress on several nodes with one agent crash (kill -KILL, no
// Deregister, the kubelet restarts it) on crashNode at crashAt.
func faultIngressCrash(crashNode string, crashAt time.Duration, victims ...string) *chaosFault {
	f := faultIngress(victims...)
	f.Kind = "ingress-crash"
	f.Mechanism += fmt.Sprintf("; at +%s kill -KILL of the agent process on %s", crashAt, crashNode)
	inject := f.inject
	f.inject = func(s *chaosStand, f *chaosFault) error {
		err := inject(s, f)
		f.after(crashAt, func() { s.killAgent(f, crashNode) })
		return err
	}
	f.restore = func(s *chaosStand, f *chaosFault) error {
		f.cancelSteps()
		return s.deleteChaosPolicies(f)
	}
	return f
}

// after runs fn at the fault's start plus d, unless the fault is restored first.
func (f *chaosFault) after(d time.Duration, fn func()) {
	f.mu.Lock()
	if f.stop == nil {
		f.stop = make(chan struct{})
	}
	stop := f.stop
	f.mu.Unlock()
	at := f.start().Add(d)
	f.wg.Go(func() {
		select {
		case <-stop:
		case <-time.After(time.Until(at)):
			fn()
		}
	})
}

func (f *chaosFault) cancelSteps() {
	f.mu.Lock()
	stop := f.stop
	f.stop = nil
	f.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	f.wg.Wait()
}

// agentCut is one NetworkPolicy of a probe cut: the agents on Targets take no new connection from the
// agents on Denied, while everything else (other namespaces, the scrape, the controller) still
// reaches them.
type agentCut struct {
	Name    string   `json:"name"`
	Targets []string `json:"targets"`
	Denied  []string `json:"denied"`
}

func (c agentCut) manifest() string {
	return fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: kconmon-chaos-%s
  namespace: %s
  labels:
    kconmon-chaos: "true"
spec:
  podSelector:
    matchExpressions:
      - {key: %s, operator: In, values: %s}
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchExpressions:
              - {key: kubernetes.io/metadata.name, operator: NotIn, values: [%q]}
        - podSelector:
            matchExpressions:
              - {key: %s, operator: NotIn, values: %s}
`, c.Name, standNamespace, chaosNodeLabel, yamlList(c.Targets), standNamespace, chaosNodeLabel, yamlList(c.Denied))
}

func (s *chaosStand) applyCuts(f *chaosFault, cuts ...agentCut) error {
	errs := make([]error, 0, len(cuts))
	for _, c := range cuts {
		err := s.apply(c.manifest())
		f.act(fmt.Sprintf("kubectl apply NetworkPolicy kconmon-chaos-%s: agents on %v take nothing from agents on %v", c.Name, c.Targets, c.Denied), err)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// cutHolds checks every denied -> target direction of the cuts from inside the denied agent's
// network namespace: no connection while cut (want false), 200 once restored (want true).
func cutHolds(s *chaosStand, cuts []agentCut, open bool) (bool, string) {
	agents, err := s.agents()
	if err != nil {
		return false, err.Error()
	}
	ok := true
	var parts []string
	for _, c := range cuts {
		for _, d := range c.Denied {
			for _, t := range c.Targets {
				r, err := s.podReach(d, agents[t].IP)
				if err != nil {
					return false, err.Error()
				}
				if open {
					ok = ok && r.Code == 200
				} else {
					ok = ok && r.Code == 0 && !r.Connected
				}
				parts = append(parts, fmt.Sprintf("%s -> %s: %s", d, t, r))
			}
		}
	}
	return ok, strings.Join(parts, "; ")
}

func (f *chaosFault) cuts() []agentCut {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []agentCut
	_ = json.Unmarshal([]byte(f.Saved["cuts"]), &out)
	return out
}

func (f *chaosFault) setCuts(cuts []agentCut) {
	data, _ := json.Marshal(cuts)
	f.save("cuts", string(data))
}

// faultPartialCut cuts the probes between victim and the peers both ways, and after shrinkAt keeps
// only the peers in kept cut: a majority cut of the node that settles at a share inside
// NodeNetworkDown's hysteresis band (the simulator's pair_block on several peers).
func faultPartialCut(victim string, kept, released []string, shrinkAt time.Duration) *chaosFault {
	cutsFor := func(peers []string) []agentCut {
		return []agentCut{{Name: "victim", Targets: []string{victim}, Denied: peers}, {Name: "peers", Targets: peers, Denied: []string{victim}}}
	}
	all := append(slices.Clone(kept), released...)
	return &chaosFault{
		Kind: "partial-cut", Victims: []string{victim}, verifyBudget: time.Minute,
		Mechanism: fmt.Sprintf("NetworkPolicies on the agents: no new connection between %s and %v both ways; after %s only %v", victim, all, shrinkAt, kept),
		inject: func(s *chaosStand, f *chaosFault) error {
			cuts := cutsFor(all)
			f.setCuts(cuts)
			err := s.applyCuts(f, cuts...)
			f.injectedAt(victim, time.Now())
			f.after(shrinkAt, func() {
				cuts := cutsFor(kept)
				f.setCuts(cuts)
				if s.applyCuts(f, cuts...) == nil {
					time.Sleep(5 * time.Second)
					ok, what := cutHolds(s, cuts, false)
					f.check("shrink", ok, what)
				}
			})
			return err
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) { return cutHolds(s, f.cuts(), false) },
		restore: func(s *chaosStand, f *chaosFault) error {
			f.cancelSteps()
			return s.deleteChaosPolicies(f)
		},
		verifyRestored: func(s *chaosStand, f *chaosFault) (bool, string) { return cutHolds(s, cutsFor(all), true) },
	}
}

// faultZoneStaged splits the zones' probes with NetworkPolicies, one direction at a time: sideA's
// agents lose sideB's at the start, sideB's lose sideA's gap later (a staged ACL). Nodes, the API
// server, the controller and the scrape stay reachable: the simulator's zone loss events.
func faultZoneStaged(sideA, sideB string, gap time.Duration) *chaosFault {
	return &chaosFault{
		Kind: "zone-staged", verifyBudget: gap + time.Minute,
		Mechanism: fmt.Sprintf("NetworkPolicies on the agents: %s's take no new connection from %s's, the other way %s later", sideB, sideA, gap),
		inject: func(s *chaosStand, f *chaosFault) error {
			var a, b []string
			for _, n := range s.allNodes() {
				switch n.Zone {
				case sideA:
					a = append(a, n.Name)
				case sideB:
					b = append(b, n.Name)
				}
			}
			if len(a) == 0 || len(b) == 0 {
				return fmt.Errorf("zones %s and %s need nodes on both sides", sideA, sideB)
			}
			f.Victims = b
			first := agentCut{Name: sideB + "-in", Targets: b, Denied: a}
			second := agentCut{Name: sideA + "-in", Targets: a, Denied: b}
			f.setCuts([]agentCut{first})
			err := s.applyCuts(f, first)
			now := time.Now()
			for _, v := range b {
				f.injectedAt(v, now)
			}
			f.after(gap, func() {
				applied := s.applyCuts(f, second)
				f.injectedAt(sideA+" <- "+sideB, time.Now())
				if applied == nil {
					f.setCuts([]agentCut{first, second})
				}
			})
			return err
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			cuts := f.cuts()
			if len(cuts) < 2 {
				return false, "second direction not cut yet"
			}
			ok, what := cutHolds(s, cuts, false)
			// Inside each zone the agents still reach each other.
			for _, c := range cuts {
				in, inWhat := cutHolds(s, []agentCut{{Targets: c.Targets[:1], Denied: c.Targets[1:]}}, true)
				ok = ok && in
				if inWhat != "" {
					what += "; same zone: " + inWhat
				}
			}
			return ok, what
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			f.cancelSteps()
			return s.deleteChaosPolicies(f)
		},
		verifyRestored: func(s *chaosStand, f *chaosFault) (bool, string) { return cutHolds(s, f.cuts(), true) },
	}
}

// faultPair drops every packet between two nodes, both ways, at each one's eth0 by the other's
// address (spec 4.1 #21).
func faultPair(a, b string) *chaosFault {
	return &chaosFault{
		Kind: "pair", Victims: []string{a, b}, verifyBudget: time.Minute,
		Mechanism: "iptables and ip6tables DROP on each node's eth0 of everything from the other node's addresses",
		inject: func(s *chaosStand, f *chaosFault) error {
			rules := append(fromPeer("pair", s.node(a), s.node(b)), fromPeer("pair", s.node(b), s.node(a))...)
			err := s.addRules(f, rules)
			now := time.Now()
			f.injectedAt(a, now)
			f.injectedAt(b, now)
			return err
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			agents, err := s.agents()
			if err != nil {
				return false, err.Error()
			}
			ab, err1 := s.podReach(a, agents[b].IP)
			ba, err2 := s.podReach(b, agents[a].IP)
			oa, err3 := s.podReach(s.observer(), agents[a].IP)
			if err := errors.Join(err1, err2, err3); err != nil {
				return false, err.Error()
			}
			ok := ab.Code == 0 && !ab.Connected && ba.Code == 0 && !ba.Connected && oa.Code == 200
			return ok, fmt.Sprintf("%s -> %s: %s; %s -> %s: %s; %s -> %s: %s", a, b, ab, b, a, ba, s.observer(), a, oa)
		},
		restore: func(s *chaosStand, f *chaosFault) error { return s.delRules(f, "") },
		verifyRestored: func(s *chaosStand, f *chaosFault) (bool, string) {
			agents, err := s.agents()
			if err != nil {
				return false, err.Error()
			}
			ab, err1 := s.podReach(a, agents[b].IP)
			ba, err2 := s.podReach(b, agents[a].IP)
			if err := errors.Join(err1, err2); err != nil {
				return false, err.Error()
			}
			return ab.Code == 200 && ba.Code == 200, fmt.Sprintf("%s -> %s: %s; %s -> %s: %s", a, b, ab, b, a, ba)
		},
	}
}

// faultZone splits the zones: every node drops everything from the other zone's node addresses.
// The split is complete, control traffic included, so the side without the control plane loses the
// API server, its controller replica and its scrape (spec 4.1 #28 with the controller and the
// metrics stack in one zone).
func faultZone(sideA, sideB string) *chaosFault {
	return &chaosFault{
		Kind: "zone", verifyBudget: time.Minute,
		Mechanism: "iptables and ip6tables DROP on every node's eth0 of everything from the other zone's node addresses",
		inject: func(s *chaosStand, f *chaosFault) error {
			var a, b []chaosNode
			for _, n := range s.allNodes() {
				switch n.Zone {
				case sideA:
					a = append(a, n)
				case sideB:
					b = append(b, n)
				}
			}
			if len(a) == 0 || len(b) == 0 {
				return fmt.Errorf("zones %s and %s need nodes on both sides", sideA, sideB)
			}
			for _, n := range b {
				f.Victims = append(f.Victims, n.Name)
			}
			cut := func(nodes, others []chaosNode) []ipRule {
				rules := make([]ipRule, 0, 2*len(nodes)*len(others))
				for _, n := range nodes {
					for _, o := range others {
						rules = append(rules, fromPeer("zone", n, o)...)
					}
				}
				return rules
			}
			all := append(slices.Clone(a), b...)
			return eachVictim(names(all), func(node string) error {
				var rules []ipRule
				if s.node(node).Zone == sideA {
					rules = cut([]chaosNode{s.node(node)}, b)
				} else {
					rules = cut([]chaosNode{s.node(node)}, a)
				}
				err := s.addRules(f, rules)
				f.injectedAt(node, time.Now())
				return err
			})
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			agents, err := s.agents()
			if err != nil {
				return false, err.Error()
			}
			var parts []string
			ok := true
			for _, n := range s.allNodes() {
				if n.Name == s.observer() {
					continue
				}
				r, err := s.podReach(s.observer(), agents[n.Name].IP)
				if err != nil {
					return false, err.Error()
				}
				cut := n.Zone != s.node(s.observer()).Zone
				part := fmt.Sprintf("%s: %s", n.Name, r)
				if cut {
					// The other side has lost the API server too, over either family.
					api, err := s.apiReach(n.Name)
					if err != nil {
						return false, err.Error()
					}
					part += ", API server " + api.String()
					ok = ok && api.Code == 0 && !api.Connected
				}
				parts = append(parts, part)
				ok = ok && (cut == (r.Code == 0 && !r.Connected)) && (cut || r.Code == 200)
			}
			return ok, "from " + s.observer() + ": " + strings.Join(parts, "; ")
		},
		restore:        func(s *chaosStand, f *chaosFault) error { return s.delRules(f, "") },
		verifyRestored: reachable,
	}
}

func names(nodes []chaosNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.Name)
	}
	return out
}

func (s *chaosStand) corednsReady() (int, error) {
	out, err := s.kubectl("-n", "kube-system", "get", "deployment", "coredns", "-o", "jsonpath={.spec.replicas} {.status.readyReplicas}")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(out)
	if len(f) < 2 {
		return 0, nil
	}
	return strconv.Atoi(f[1])
}

// faultCoreDNS scales CoreDNS to zero: every cluster DNS query fails (spec 4.1 #30).
func faultCoreDNS() *chaosFault {
	return &chaosFault{
		Kind: "coredns", Mechanism: "kubectl scale deployment/coredns --replicas=0", verifyBudget: 2 * time.Minute,
		inject: func(s *chaosStand, f *chaosFault) error {
			out, err := s.kubectl("-n", "kube-system", "get", "deployment", "coredns", "-o", "jsonpath={.spec.replicas}")
			if err != nil {
				return err
			}
			f.save("replicas", out)
			_, err = s.kubectl("-n", "kube-system", "scale", "deployment", "coredns", "--replicas=0")
			f.act("scale coredns 0 (was "+out+")", err)
			f.injectedAt("coredns", time.Now())
			return err
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			out, err := s.kubectl("-n", "kube-system", "get", "pods", "-l", "k8s-app=kube-dns", "-o", "name")
			if err != nil {
				return false, err.Error()
			}
			eps, err := s.kubectl("-n", "kube-system", "get", "endpointslices", "-l", "kubernetes.io/service-name=kube-dns",
				"-o", "jsonpath={range .items[*].endpoints[*]}{.addresses[0]} {end}")
			if err != nil {
				return false, err.Error()
			}
			return out == "" && strings.TrimSpace(eps) == "", fmt.Sprintf("kube-dns pods %q, endpoints %q", out, eps)
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			n := f.saved("replicas")
			if n == "" || n == "0" {
				n = "2"
			}
			_, err := s.kubectl("-n", "kube-system", "scale", "deployment", "coredns", "--replicas="+n)
			f.act("scale coredns "+n, err)
			return err
		},
		verifyRestored: func(s *chaosStand, f *chaosFault) (bool, string) {
			want, _ := strconv.Atoi(f.saved("replicas"))
			got, err := s.corednsReady()
			if err != nil {
				return false, err.Error()
			}
			return got >= max(want, 1), fmt.Sprintf("coredns ready %d of %d", got, want)
		},
	}
}

// pmtuReport reads the victim agent's path MTU towards each peer from its own /metrics.
func (s *chaosStand) pmtuReport(victim string) (found, probe map[string]float64, err error) {
	agents, err := s.agents()
	if err != nil {
		return nil, nil, err
	}
	text, err := s.agentMetricsText(agents[victim].IP)
	if err != nil {
		return nil, nil, err
	}
	found, probe = map[string]float64{}, map[string]float64{}
	for _, n := range s.allNodes() {
		if n.Name == victim {
			continue
		}
		pair := map[string]string{"source_node": victim, "destination_node": n.Name}
		if v, ok := metricValue(text, "kconmon_ng_pmtu_bytes", pair); ok {
			found[n.Name] = v
		}
		if v, ok := metricValue(text, "kconmon_ng_pmtu_probe_bytes", pair); ok {
			probe[n.Name] = v
		}
	}
	return found, probe, nil
}

// faultPMTU black-holes the victim's outgoing full-size datagrams: encapsulated packets above
// chaosPMTULimit plus the encapsulation, with UDP inside, are dropped on eth0 without an ICMP error.
// UDP only: the agent's PMTU probe is UDP, and TCP leaves the node in GSO super-packets whose length
// says nothing about the segments on the wire (spec 4.1 #29, one node as the source).
func faultPMTU(victim string) *chaosFault {
	return &chaosFault{
		Kind: "pmtu", Victims: []string{victim}, verifyBudget: 3 * time.Minute,
		inject: func(s *chaosStand, f *chaosFault) error {
			agents, err := s.agents()
			if err != nil {
				return err
			}
			if agents[victim].IP == s.node(victim).IP {
				// Host-network probes are plain UDP. Only drop large packets to the peer nodes.
				f.Mechanism = "host network: drop oversized UDP to peer IPs on eth0"
				var rules []ipRule
				for _, peer := range s.allNodes() {
					if peer.Name == victim {
						continue
					}
					rules = append(rules, ipRule{Node: victim, Table: "raw", Chain: "OUTPUT", Match: []string{"-o", "eth0", "-p", "udp", "-d", peer.IP, "-m", "length", "--length", fmt.Sprintf("%d:65535", chaosPMTULimit+1)}, ID: chaosComment + ":pmtu:" + peer.Name})
				}
				err = s.addRules(f, rules)
				f.injectedAt(victim, time.Now())
				return err
			}
			m, overhead, inner := s.encapMatch()
			f.Mechanism = fmt.Sprintf("iptables DROP on eth0 out of %s above %d bytes outer (%d inner) with UDP inside (u32 %s)",
				strings.Join(m, " "), chaosPMTULimit+overhead, chaosPMTULimit, inner)
			match := append([]string{"-o", "eth0"}, m...)
			match = append(match, "-m", "length", "--length", fmt.Sprintf("%d:65535", chaosPMTULimit+overhead+1), "-m", "u32", "--u32", inner)
			err = s.addRules(f, []ipRule{{Node: victim, Table: "raw", Chain: "OUTPUT", Match: match, ID: chaosComment + ":pmtu:" + victim}})
			f.injectedAt(victim, time.Now())
			return err
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			found, probe, err := s.pmtuReport(victim)
			if err != nil {
				return false, err.Error()
			}
			under := 0
			for peer, v := range found {
				if v <= chaosPMTULimit && v < probe[peer] {
					under++
				}
			}
			return under > 0 && under*2 >= len(found), fmt.Sprintf("path MTU from %s: %v (probe sizes %v)", victim, found, probe)
		},
		restore: func(s *chaosStand, f *chaosFault) error { return s.delRules(f, victim) },
		verifyRestored: func(s *chaosStand, f *chaosFault) (bool, string) {
			found, probe, err := s.pmtuReport(victim)
			if err != nil {
				return false, err.Error()
			}
			ok := len(found) > 0
			for peer, v := range found {
				ok = ok && v == probe[peer]
			}
			return ok, fmt.Sprintf("path MTU from %s: %v (probe sizes %v)", victim, found, probe)
		},
	}
}

// agentPID is the agent process on node, 0 when none runs.
func (s *chaosStand) agentPID(node string) (int, error) {
	out, err := s.nodeSh(node, `pgrep -f '^kconmon-ng-agent' | head -n 1; true`)
	if err != nil || out == "" {
		return 0, err
	}
	return strconv.Atoi(out)
}

// recreateAgent deletes the victim's agent pod, so its replacement starts without the kubelet's
// back-off, and waits for it to be ready and labelled.
func (s *chaosStand) recreateAgent(f *chaosFault, victim string) error {
	agents, err := s.agents()
	if err != nil {
		return err
	}
	old := agents[victim].Pod
	_, err = s.kubectl("-n", standNamespace, "delete", "pod", old, "--wait=false")
	f.act("kubectl delete pod "+old, err)
	if err != nil {
		return err
	}
	a, err := s.waitForAgentReplacement(victim, agents[victim])
	if err != nil {
		return err
	}
	_, err = s.labelAgents()
	f.act("new agent pod "+a.Pod+" ready, labelled", err)
	return err
}

// waitForAgentReplacement waits for a new Ready pod on the same node. Only the
// chaos cases need to relabel pods, which can itself change a Cilium identity.
func (s *chaosStand) waitForAgentReplacement(victim string, old chaosAgent) (chaosAgent, error) {
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		time.Sleep(3 * time.Second)
		agents, err := s.agents()
		if err != nil {
			continue
		}
		if a := agents[victim]; a.Pod != "" && a.Pod != old.Pod && a.UID != "" && a.UID != old.UID && a.Ready {
			return a, nil
		}
	}
	return chaosAgent{}, fmt.Errorf("no ready agent pod replaced %s on %s within 3m", old.Pod, victim)
}

// faultCrashLoop kills the victim's agent process each time it has run for runFor, without
// Deregister, so the kubelet restarts it with its growing back-off into CrashLoopBackOff
// (spec 4.1 #23, a crash loop that registers between crashes).
func faultCrashLoop(victim string, runFor time.Duration) *chaosFault {
	return &chaosFault{
		Kind: "crashloop", Victims: []string{victim}, verifyBudget: 4 * time.Minute,
		Mechanism: fmt.Sprintf("kill -KILL of the agent process %s after each start", runFor),
		inject: func(s *chaosStand, f *chaosFault) error {
			agents, err := s.agents()
			if err != nil {
				return err
			}
			f.save("restarts", strconv.Itoa(agents[victim].Restarts))
			f.stop = make(chan struct{})
			f.wg.Go(func() {
				seen := map[int]time.Time{}
				for {
					select {
					case <-f.stop:
						return
					case <-time.After(2 * time.Second):
					}
					pid, err := s.agentPID(victim)
					if err != nil || pid == 0 {
						continue
					}
					if _, ok := seen[pid]; !ok {
						seen[pid] = time.Now()
					}
					if time.Since(seen[pid]) >= runFor {
						_, err := s.nodeSh(victim, fmt.Sprintf("kill -KILL %d", pid))
						f.act(fmt.Sprintf("kill -KILL agent pid %d on %s", pid, victim), err)
					}
				}
			})
			f.injectedAt(victim, time.Now())
			return nil
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			agents, err := s.agents()
			if err != nil {
				return false, err.Error()
			}
			before, _ := strconv.Atoi(f.saved("restarts"))
			a := agents[victim]
			return a.Restarts-before >= 2 && a.Waiting == "CrashLoopBackOff", fmt.Sprintf("%s restarts %d (from %d), waiting %q", a.Pod, a.Restarts, before, a.Waiting)
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			close(f.stop)
			f.wg.Wait()
			return s.recreateAgent(f, victim)
		},
		verifyRestored: reachable,
	}
}

// Resolve the agent's cgroup inside its kind node. A disappearing PID must
// never turn a quota write into a write to the root cgroup.
func agentCgroup(pid int) string {
	return fmt.Sprintf(`set -eu
path=$(sed -n 's/^0:://p' /proc/%d/cgroup)
case "$path" in /?*) ;; *) exit 1 ;; esac
cg=/sys/fs/cgroup$path
test "$(cat "$cg/cgroup.procs")" = "%d"
`, pid, pid)
}

type quotaSample struct {
	pid                int
	path               string
	periods, throttled uint64
	usec               uint64
}

func (s quotaSample) confirmsOverload(prev quotaSample) bool {
	if prev.pid == 0 || s.pid != prev.pid || s.path != prev.path || s.periods <= prev.periods ||
		s.throttled < prev.throttled || s.usec <= prev.usec {
		return false
	}
	// At the stand's 500ms period, four active periods span the two-second
	// check interval. Require a majority throttled, not a single busy tick.
	n, hot := s.periods-prev.periods, s.throttled-prev.throttled
	return n >= 4 && hot <= n && hot > n/2
}

// faultOverload applies cpu.max to the agent and reapplies it after a restart.
// Verify the imposed load independently of alert state. A throttled agent
// can still answer /readyz between two throttling periods.
func faultOverload(victim, cpuMax string) *chaosFault {
	var previous quotaSample // used only by the sequential injection checks
	return &chaosFault{
		Kind: "overload", Victims: []string{victim}, verifyBudget: 2 * time.Minute,
		Mechanism: "agent container cgroup cpu.max " + cpuMax + " (quota period, microseconds), kept on every restart",
		inject: func(s *chaosStand, f *chaosFault) error {
			f.stop = make(chan struct{})
			apply := func() (int, error) {
				pid, err := s.agentPID(victim)
				if err != nil {
					return 0, err
				}
				if pid == 0 {
					return 0, errors.New("agent PID missing before quota injection")
				}
				out, err := s.nodeSh(victim, agentCgroup(pid)+fmt.Sprintf(`cat "$cg/cpu.max"; echo %q > "$cg/cpu.max"`, cpuMax))
				if err == nil && f.saved("cpu.max") == "" {
					f.save("cpu.max", out)
				}
				f.act(fmt.Sprintf("cpu.max %s on agent pid %d (was %s)", cpuMax, pid, out), err)
				return pid, err
			}
			pid, err := apply()
			f.injectedAt(victim, time.Now())
			if err != nil {
				return err
			}
			f.wg.Go(func() {
				for {
					select {
					case <-f.stop:
						return
					case <-time.After(3 * time.Second):
					}
					if now, err := s.agentPID(victim); err == nil && now != 0 && now != pid {
						if p, err := apply(); err == nil {
							pid = p
						}
					}
				}
			})
			return nil
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			pid, err := s.agentPID(victim)
			if err != nil || pid == 0 {
				previous = quotaSample{}
				return false, fmt.Sprintf("agent PID unavailable on %s: %v", victim, err)
			}
			out, err := s.nodeSh(victim, agentCgroup(pid)+`cat "$cg/cpu.max"
echo "$path"
awk '$1=="nr_periods"{p=$2} $1=="nr_throttled"{t=$2} $1=="throttled_usec"{u=$2} END{print p,t,u}' "$cg/cpu.stat"`)
			quota, counters, ok := strings.Cut(out, "\n")
			now := quotaSample{pid: pid}
			_, parseErr := fmt.Sscan(counters, &now.path, &now.periods, &now.throttled, &now.usec)
			if err != nil || !ok || quota != cpuMax || parseErr != nil {
				previous = quotaSample{}
				return false, fmt.Sprintf("agent pid %d cpu.max and counters %q, read %v, parse %v", pid, out, err, parseErr)
			}
			confirmed := now.confirmsOverload(previous)
			previous = now
			return confirmed, fmt.Sprintf("agent pid %d cpu.max %s nr_periods %d nr_throttled %d throttled_usec %d", pid, quota, now.periods, now.throttled, now.usec)
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			close(f.stop)
			f.wg.Wait()
			orig := f.saved("cpu.max")
			if orig == "" {
				return nil
			}
			pid, err := s.agentPID(victim)
			if err != nil || pid == 0 {
				return err
			}
			_, err = s.nodeSh(victim, agentCgroup(pid)+fmt.Sprintf(`echo %q > "$cg/cpu.max"; test "$(cat "$cg/cpu.max")" = %q`, orig, orig))
			f.act("cpu.max "+orig+" restored", err)
			return err
		},
		verifyRestored: reachable,
	}
}

func (s *chaosStand) nodeReady(node string) bool {
	out, err := s.kubectl("get", "node", node, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
	return err == nil && out == "True"
}

// faultReboot is a planned reboot after cordon: the kubelet stops, the agent gets SIGTERM and
// deregisters (crictl stop with the pod's 30 s grace), the node container stops, and at restore it
// starts again, the node turns Ready and is uncordoned. The host's boot_id stays (docker restart
// keeps the kernel), so boot-time exclusions are not exercised (spec 4.1 #2).
func faultReboot(victim string) *chaosFault {
	return &chaosFault{
		Kind: "reboot", Victims: []string{victim}, verifyBudget: 2 * time.Minute,
		Mechanism: "kubectl cordon; systemctl stop kubelet; crictl stop --timeout 30 (agent); docker stop; docker start at restore; uncordon",
		inject: func(s *chaosStand, f *chaosFault) error {
			_, err := s.kubectl("cordon", victim)
			f.act("kubectl cordon "+victim, err)
			if err != nil {
				return err
			}
			_, err = s.nodeSh(victim, "systemctl stop kubelet")
			f.act("systemctl stop kubelet", err)
			if err != nil {
				return err
			}
			f.injectedAt(victim, time.Now())
			id, err := s.nodeSh(victim, `crictl ps --name '^agent$' -q | head -n 1`)
			f.act("crictl ps agent: "+id, err)
			if err == nil && id != "" {
				_, err = runCmd(60*time.Second, "", "docker", "exec", victim, "crictl", "stop", "--timeout", "30", id)
				f.act("crictl stop --timeout 30 "+id, err)
			}
			_, err2 := s.docker("stop", "-t", "10", victim)
			f.act("docker stop "+victim, err2)
			return errors.Join(err, err2)
		},
		verify: func(s *chaosStand, f *chaosFault) (bool, string) {
			out, err := s.docker("inspect", "-f", "{{.State.Running}}", victim)
			if err != nil {
				return false, err.Error()
			}
			ready := s.nodeReady(victim)
			return out == "false" && !ready, fmt.Sprintf("%s running %s, Ready %v", victim, out, ready)
		},
		restore: func(s *chaosStand, f *chaosFault) error {
			_, err := s.docker("start", victim)
			f.act("docker start "+victim, err)
			if err != nil {
				return err
			}
			deadline := time.Now().Add(5 * time.Minute)
			for !s.nodeReady(victim) && time.Now().Before(deadline) {
				time.Sleep(3 * time.Second)
			}
			_, err = s.kubectl("uncordon", victim)
			f.act("kubectl uncordon "+victim, err)
			if lerr := s.loadNodes(); lerr != nil {
				err = errors.Join(err, lerr)
			}
			f.act("node "+victim+" address after the restart: "+s.node(victim).IP, nil)
			return err
		},
		verifyRestored: func(s *chaosStand, f *chaosFault) (bool, string) {
			if _, err := s.labelAgents(); err != nil {
				return false, err.Error()
			}
			return reachable(s, f)
		},
	}
}

// leaseHolder is the controller pod holding the leader Lease, and the node it runs on.
func (s *chaosStand) leaseHolder() (pod, node string, err error) {
	pod, err = s.kubectl("-n", standNamespace, "get", "lease", standRelease+"-controller", "-o", "jsonpath={.spec.holderIdentity}")
	if err != nil || pod == "" {
		return pod, "", err
	}
	node, err = s.kubectl("-n", standNamespace, "get", "pod", pod, "-o", "jsonpath={.spec.nodeName}")
	return pod, node, err
}

// moveLeader makes the controller replica on node the leader: it deletes the leading pod elsewhere
// and waits for the Lease to move and both replicas to be ready again.
func (s *chaosStand) moveLeader(node string) (string, error) {
	pod, at, err := s.leaseHolder()
	if err != nil {
		return "", err
	}
	if at == node {
		return "leader " + pod + " already on " + node, nil
	}
	// The deleted leader's replacement lands on the same node and can win the lease before the
	// replica on node retries, so every holder elsewhere is deleted in turn until node's wins.
	var deleted []string
	deadline := time.Now().Add(6 * time.Minute)
	for time.Now().Before(deadline) {
		np, nat, err := s.leaseHolder()
		switch {
		case err != nil || np == "":
		case nat == node:
			ready, err := s.kubectl("-n", standNamespace, "get", "deployment", standRelease+"-controller", "-o", "jsonpath={.status.readyReplicas}")
			if err == nil && ready == "2" {
				return fmt.Sprintf("deleted leader %s on %s; %s on %s leads", strings.Join(deleted, ", then "), at, np, nat), nil
			}
		case !slices.Contains(deleted, np):
			if _, err := s.kubectl("-n", standNamespace, "delete", "pod", np, "--wait=false"); err != nil {
				return "", err
			}
			deleted = append(deleted, np)
		}
		time.Sleep(3 * time.Second)
	}
	return "", fmt.Errorf("the lease did not move to %s within 6m (deleted %v)", node, deleted)
}

// cleanupStand undoes whatever a killed run left: DROP rules, the ingress policy, paused or stopped
// nodes, cordons, CoreDNS at zero.
func (s *chaosStand) cleanupStand() []string {
	var done []string
	for _, n := range s.allNodes() {
		if s.paused(n.Name) {
			if _, err := s.docker("unpause", n.Name); err == nil {
				done = append(done, "unpaused "+n.Name)
			}
		}
		if out, err := s.docker("inspect", "-f", "{{.State.Running}}", n.Name); err == nil && out == "false" {
			if _, err := s.docker("start", n.Name); err == nil {
				done = append(done, "started "+n.Name)
			}
		}
	}
	for _, n := range s.plainWorkers() {
		if err := clearBurst(s, n.Name); err != nil {
			s.logf("netem cleanup: %v", err)
		}
	}
	if _, err := writerRule(s, "-C"); err == nil {
		if _, err = writerRule(s, "-D"); err == nil {
			done = append(done, "restored vmalert writes")
		}
	}
	done = append(done, s.cleanupRules()...)
	if out, _ := s.kubectl("-n", standNamespace, "delete", "networkpolicy", "-l", "kconmon-chaos=true", "--ignore-not-found", "-o", "name"); strings.Contains(out, "/") {
		done = append(done, "deleted "+out)
	}
	if out, err := s.kubectl("get", "nodes", "-o", `jsonpath={range .items[?(@.spec.unschedulable==true)]}{.metadata.name} {end}`); err == nil {
		for n := range strings.FieldsSeq(out) {
			if _, err := s.kubectl("uncordon", n); err == nil {
				done = append(done, "uncordoned "+n)
			}
		}
	}
	if out, err := s.kubectl("-n", "kube-system", "get", "deployment", "coredns", "-o", "jsonpath={.spec.replicas}"); err == nil && out == "0" {
		if _, err := s.kubectl("-n", "kube-system", "scale", "deployment", "coredns", "--replicas=2"); err == nil {
			done = append(done, "coredns back to 2")
		}
	}
	return done
}

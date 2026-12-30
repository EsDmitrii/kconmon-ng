package alerting

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The console's agent-missing template is the per-node branch of the chart's KconmonAgentsMissing:
// the chart's record of it where the chart writes one, else the same condition from the controller's
// per-node presence gauges, so a console without the chart's rules still renders a working rule.
func TestAgentMissingRendersPerNode(t *testing.T) {
	for prefix, want := range map[string]string{
		MetricPrefix: `group by (node) (last_over_time(kconmon:agent_missing:bool[7m]) == 1) or (group by (node) ((avg_over_time((max by (node) (max_over_time(kconmon_ng_node_agent_pod{state="crashloop"}[6m])) == 1 or clamp_max(max by (node) (last_over_time(kconmon_ng_node_agent_pod{state=~"pending|crashloop"}[2m30s])) + (max by (node) (last_over_time(kconmon_ng_node_agent_pod{state="not_ready"}[2m30s])) unless on (node) max by (node) (last_over_time(kconmon_ng_node_agent{external="false",state="registered"}[2m30s])) == 1 or 0 * max by (node) (last_over_time(kconmon_ng_node_agent_pod{state=~"pending|crashloop"}[2m30s]))) + max by (node) (last_over_time(kconmon_ng_node_agent{external="false",state="absent"}[2m30s])), 1))[15m:1m]) > 0.5 and on (node) group by (node) (max_over_time((max by (node) (sum_over_time(kconmon_ng_node_agent_pod{state="crashloop"}[15m])) >= 3 and on (node) max by (node) (avg_over_time(kconmon_ng_node_agent_pod{state="crashloop"}[15m])) > 0.06)[6m:1m])) or avg_over_time((clamp_max(max by (node) (last_over_time(kconmon_ng_node_agent_pod{state=~"pending|crashloop"}[2m30s])) + (max by (node) (last_over_time(kconmon_ng_node_agent_pod{state="not_ready"}[2m30s])) unless on (node) max by (node) (last_over_time(kconmon_ng_node_agent{external="false",state="registered"}[2m30s])) == 1 or 0 * max by (node) (last_over_time(kconmon_ng_node_agent_pod{state=~"pending|crashloop"}[2m30s]))) + max by (node) (last_over_time(kconmon_ng_node_agent{external="false",state="absent"}[2m30s])), 1))[15m:1m]) > 0.5) and on (node) (max_over_time((clamp_max(max by (node) (last_over_time(kconmon_ng_node_agent_pod{state=~"pending|crashloop"}[2m30s])) + (max by (node) (last_over_time(kconmon_ng_node_agent_pod{state="not_ready"}[2m30s])) unless on (node) max by (node) (last_over_time(kconmon_ng_node_agent{external="false",state="registered"}[2m30s])) == 1 or 0 * max by (node) (last_over_time(kconmon_ng_node_agent_pod{state=~"pending|crashloop"}[2m30s]))) + max by (node) (last_over_time(kconmon_ng_node_agent{external="false",state="absent"}[2m30s])), 1))[2m:1m]) == 1 or max by (node) (max_over_time(kconmon_ng_node_agent_pod{state="crashloop"}[6m])) == 1 and on (node) group by (node) (max_over_time((max by (node) (sum_over_time(kconmon_ng_node_agent_pod{state="crashloop"}[15m])) >= 3 and on (node) max by (node) (avg_over_time(kconmon_ng_node_agent_pod{state="crashloop"}[15m])) > 0.06)[6m:1m]))) and on (node) min by (node) (min_over_time(kconmon_ng_node_ready[15m])) == 1 and on (node) group by (node) (last_over_time(kconmon_ng_node_ready[2m30s] offset 15m)) or min_over_time((max by (node) (last_over_time(kconmon_ng_node_agent{external="false",state="lost"}[2m30s])))[10m:1m]) == 1 and on (node) min by (node) (min_over_time(kconmon_ng_node_ready[10m])) == 1 and on (node) group by (node) (last_over_time(kconmon_ng_node_ready[2m30s] offset 10m))) unless on (node) kconmon_ng_node_schedulable == 0 unless on (node) max_over_time(kconmon:node_down:bool[10m]) == 1 unless on () max_over_time(kconmon:cluster_down:bool[10m]) == 1 unless on () max_over_time(kconmon:zone_split:bool[10m]) == 1 unless on () group(last_over_time(kconmon:agent_missing:bool[7m])))`,
		"acme_net":   `group by (node) (last_over_time(kconmon:agent_missing:bool[7m]) == 1) or (group by (node) ((avg_over_time((max by (node) (max_over_time(acme_net_node_agent_pod{state="crashloop"}[6m])) == 1 or clamp_max(max by (node) (last_over_time(acme_net_node_agent_pod{state=~"pending|crashloop"}[2m30s])) + (max by (node) (last_over_time(acme_net_node_agent_pod{state="not_ready"}[2m30s])) unless on (node) max by (node) (last_over_time(acme_net_node_agent{external="false",state="registered"}[2m30s])) == 1 or 0 * max by (node) (last_over_time(acme_net_node_agent_pod{state=~"pending|crashloop"}[2m30s]))) + max by (node) (last_over_time(acme_net_node_agent{external="false",state="absent"}[2m30s])), 1))[15m:1m]) > 0.5 and on (node) group by (node) (max_over_time((max by (node) (sum_over_time(acme_net_node_agent_pod{state="crashloop"}[15m])) >= 3 and on (node) max by (node) (avg_over_time(acme_net_node_agent_pod{state="crashloop"}[15m])) > 0.06)[6m:1m])) or avg_over_time((clamp_max(max by (node) (last_over_time(acme_net_node_agent_pod{state=~"pending|crashloop"}[2m30s])) + (max by (node) (last_over_time(acme_net_node_agent_pod{state="not_ready"}[2m30s])) unless on (node) max by (node) (last_over_time(acme_net_node_agent{external="false",state="registered"}[2m30s])) == 1 or 0 * max by (node) (last_over_time(acme_net_node_agent_pod{state=~"pending|crashloop"}[2m30s]))) + max by (node) (last_over_time(acme_net_node_agent{external="false",state="absent"}[2m30s])), 1))[15m:1m]) > 0.5) and on (node) (max_over_time((clamp_max(max by (node) (last_over_time(acme_net_node_agent_pod{state=~"pending|crashloop"}[2m30s])) + (max by (node) (last_over_time(acme_net_node_agent_pod{state="not_ready"}[2m30s])) unless on (node) max by (node) (last_over_time(acme_net_node_agent{external="false",state="registered"}[2m30s])) == 1 or 0 * max by (node) (last_over_time(acme_net_node_agent_pod{state=~"pending|crashloop"}[2m30s]))) + max by (node) (last_over_time(acme_net_node_agent{external="false",state="absent"}[2m30s])), 1))[2m:1m]) == 1 or max by (node) (max_over_time(acme_net_node_agent_pod{state="crashloop"}[6m])) == 1 and on (node) group by (node) (max_over_time((max by (node) (sum_over_time(acme_net_node_agent_pod{state="crashloop"}[15m])) >= 3 and on (node) max by (node) (avg_over_time(acme_net_node_agent_pod{state="crashloop"}[15m])) > 0.06)[6m:1m]))) and on (node) min by (node) (min_over_time(acme_net_node_ready[15m])) == 1 and on (node) group by (node) (last_over_time(acme_net_node_ready[2m30s] offset 15m)) or min_over_time((max by (node) (last_over_time(acme_net_node_agent{external="false",state="lost"}[2m30s])))[10m:1m]) == 1 and on (node) min by (node) (min_over_time(acme_net_node_ready[10m])) == 1 and on (node) group by (node) (last_over_time(acme_net_node_ready[2m30s] offset 10m))) unless on (node) acme_net_node_schedulable == 0 unless on (node) max_over_time(kconmon:node_down:bool[10m]) == 1 unless on () max_over_time(kconmon:cluster_down:bool[10m]) == 1 unless on () max_over_time(kconmon:zone_split:bool[10m]) == 1 unless on () group(last_over_time(kconmon:agent_missing:bool[7m])))`,
	} {
		got, err := NewRenderer(prefix).Render(Rule{Kind: KindAgentMissing})
		if err != nil {
			t.Fatalf("Render(agent-missing, %s): %v", prefix, err)
		}
		if got != want {
			t.Errorf("agent-missing with prefix %s:\n got: %s\nwant: %s", prefix, got, want)
		}
	}
}

// The templates read the chart's records by name; a record the chart no longer writes would leave the
// agent-missing template on its own verdict and the suppressions reading nothing, with no error anywhere.
func TestTemplateRecordsAreWrittenByTheChart(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "charts", "kconmon-ng", "templates", "_rules_*.tpl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no rule templates: %v", err)
	}
	var raw []byte
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(append(raw, b...), '\n')
	}
	for _, rec := range []string{AgentMissingRecord, NodeDownRecord, PairDownRecord, ClusterDownRecord, ZoneSplitRecord} {
		if !regexp.MustCompile(`(?m)^- record: ` + regexp.QuoteMeta(rec) + `$`).Match(raw) {
			t.Errorf("the chart writes no record %s", rec)
		}
	}
}

// The alert simulator runs a scenario's console rules from these files, beside the chart's rules; a
// stale copy would test an expression the console no longer renders.
func TestSimConsoleTemplatesAreTheRenderedOnes(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "hack", "alert-sim", "testdata", "console", "*.promql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no hack/alert-sim/testdata/console/*.promql")
	}
	for _, f := range files {
		kind := strings.TrimSuffix(filepath.Base(f), ".promql")
		want, err := NewRenderer(MetricPrefix).Render(Rule{Kind: kind})
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(raw)); got != want {
			t.Errorf("%s is not the %s template the console renders: write it again from Render", f, kind)
		}
	}
}

// spec30AlertNames is the 3.0 alert table (spec 3.5) plus the console self-monitoring alerts.
var spec30AlertNames = []string{
	"ClusterNetworkDown", "ClusterNetworkDegraded", "ZonePartition", "NodesUnreachable",
	"NodeNetworkDown", "NodeLost", "NodeNetworkDegraded", "NodeNetworkLossChronic", "NodeNetworkFlapping",
	"NodePathMTUBlackHole", "NodeUplinkDegraded",
	"KconmonAgentUnresponsive", "KconmonAgentsMissing", "KconmonAgentStarved", "KconmonAgentNotReporting",
	"PairNetworkDown", "TCPChecksFailing", "UDPLossHigh", "PathMTUBlackHole", "ZonePathMTUBlackHole",
	"TCPProbesFailingClusterWide", "DNSFailingClusterWide", "DNSChecksFailing", "ExternalTargetDown",
	"ExternalChecksFailing",
	"KconmonControllerDown", "KconmonControllerNotScraped", "KconmonControllerDegraded", "KconmonExternalAgentDown",
	"KconmonRecordsMissing",
	"KconmonConsoleDown", "KconmonConsoleIngesterDisconnected", "KconmonConsoleStoreErrors", "KconmonConsoleWebhookDeliveryFailing",
}

func TestChartAlertNamesAreThe30AlertSet(t *testing.T) {
	got := slices.Sorted(slices.Values(ChartAlertNames))
	want := slices.Sorted(slices.Values(spec30AlertNames))
	if !slices.Equal(got, want) {
		t.Errorf("ChartAlertNames = %v\nwant %v", got, want)
	}
	if len(slices.Compact(slices.Clone(got))) != len(got) {
		t.Errorf("ChartAlertNames has duplicates: %v", got)
	}
}

// shippedAlertNames reads every `- alert: <name>` line of the chart's templates, wherever a rule
// file lives.
func shippedAlertNames(t *testing.T) []string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "charts", "kconmon-ng", "templates")
	var names []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || (!strings.HasSuffix(path, ".tpl") && !strings.HasSuffix(path, ".yaml")) {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for n, line := range strings.Split(string(raw), "\n") {
			got, ok := alertNamesInLine(line)
			if !ok {
				return fmt.Errorf("%s:%d: templated alert name without a quoted name: %s", path, n+1, strings.TrimSpace(line))
			}
			names = append(names, got...)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read chart templates: %v", err)
	}
	if len(names) == 0 {
		t.Fatal("no `- alert:` line in the chart templates")
	}
	return names
}

var quotedAlertName = regexp.MustCompile(`"([A-Z][A-Za-z0-9_]*)"`)

// alertNamesInLine returns the alert names one template line ships. A templated name yields every
// quoted CamelCase literal in it; ok is false when a templated name has none, so a name the scan
// cannot see fails the test instead of passing it. prometheusRule.additionalRules is the operator's,
// spliced in as "- alert: {{ .alert }}", and ships no chart name.
func alertNamesInLine(line string) (names []string, ok bool) {
	name, found := strings.CutPrefix(strings.TrimSpace(line), "- alert: ")
	if !found {
		return nil, true
	}
	name = strings.TrimSpace(name)
	if name == "{{ .alert }}" {
		return nil, true
	}
	if !strings.Contains(name, "{{") {
		return []string{name}, true
	}
	for _, m := range quotedAlertName.FindAllStringSubmatch(name, -1) {
		names = append(names, m[1])
	}
	return names, len(names) > 0
}

// A console rule must never take the name of an alert the chart ships: two different alerts under one
// name read as one in every route, silence and inhibit rule.
func TestEveryShippedChartAlertIsReserved(t *testing.T) {
	for _, name := range shippedAlertNames(t) {
		if !slices.Contains(ChartAlertNames, name) {
			t.Errorf("the chart ships %s, ChartAlertNames does not reserve it", name)
		}
	}
}

// The reverse direction: a reserved name the chart does not ship refuses console names for nothing,
// and usually means an alert of spec 3.5 was renamed or dropped.
func TestEveryReservedChartAlertIsShipped(t *testing.T) {
	shipped := shippedAlertNames(t)
	for _, name := range ChartAlertNames {
		if !slices.Contains(shipped, name) {
			t.Errorf("ChartAlertNames reserves %s, the chart templates do not ship it", name)
		}
	}
}

// The alerts the chart removed stay reserved, and none of them is shipped again under the same name.
func TestRemovedChartAlertNamesAreNotShipped(t *testing.T) {
	shipped := shippedAlertNames(t)
	want := []string{"NodeIsolated", "NodeUnreachable", "PairWentSilent", "ZoneChecksFailing", "ZoneLossHigh"}
	if got := slices.Sorted(slices.Values(RemovedChartAlertNames)); !slices.Equal(got, want) {
		t.Errorf("RemovedChartAlertNames = %v, want %v", got, want)
	}
	for _, name := range RemovedChartAlertNames {
		if slices.Contains(ChartAlertNames, name) || slices.Contains(shipped, name) {
			t.Errorf("%s is both removed and shipped", name)
		}
	}
}

func TestChartNameConflict(t *testing.T) {
	cases := map[string]struct {
		alert string
		sub   string
	}{
		"node lost":                    {"NodeLost", "built-in"},
		"node-network-down":            {"NodeNetworkDown", "built-in"},
		"kconmon console store errors": {"KconmonConsoleStoreErrors", "built-in"},
		"node isolated":                {"NodeIsolated", "before 3.0.0"},
		"zone_loss_high":               {"Zone_loss_high", ""},
		"ZoneLossHigh":                 {"ZoneLossHigh", "before 3.0.0"},
		"pair udp loss":                {"PairUdpLoss", ""},
		"!!!":                          {"", ""},
	}
	for name, tc := range cases {
		alert, msg := ChartNameConflict(name)
		if tc.sub == "" {
			if msg != "" {
				t.Errorf("ChartNameConflict(%q) = %q, %q; want no conflict", name, alert, msg)
			}
			continue
		}
		if alert != tc.alert || !strings.Contains(msg, tc.sub) || !strings.Contains(msg, `"`+tc.alert+`"`) {
			t.Errorf("ChartNameConflict(%q) = %q, %q; want alert %q and a message with %q", name, alert, msg, tc.alert, tc.sub)
		}
	}
}

// A templated `- alert:` line still ships names: t44b3 writes the DNS and external pair as a ternary.
// Only the operator's own `{{ .alert }}` line carries no chart name.
func TestAlertNamesInLine(t *testing.T) {
	cases := []struct {
		line string
		want []string
		ok   bool
	}{
		{`- alert: NodeLost`, []string{"NodeLost"}, true},
		{`  - alert: {{ .alert }}`, nil, true},
		{`- alert: {{ ternary "DNSFailingClusterWide" "ExternalTargetDown" $dns }}`, []string{"DNSFailingClusterWide", "ExternalTargetDown"}, true},
		{`- alert: {{ ternary "DNSChecksFailing" "ExternalChecksFailing" $dns }}`, []string{"DNSChecksFailing", "ExternalChecksFailing"}, true},
		{`- alert: {{ $name }}`, nil, false},
		{`  expr: up == 0`, nil, true},
	}
	for _, tc := range cases {
		got, ok := alertNamesInLine(tc.line)
		if ok != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("alertNamesInLine(%q) = %v, %v; want %v, %v", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}

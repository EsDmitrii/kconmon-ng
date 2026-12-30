//go:build e2e

package e2e

import (
	"fmt"
	"testing"
)

// Only the fresh, healthy rules stand has these invariants. Each query must
// return one zero. Missing prerequisites produce no result and fail closed.
func sparseGuard(rec string) string {
	switch rec {
	case "kconmon:pair_down_away:bool":
		return "max(abs(kconmon:pair_down:bool))"
	case "kconmon:pmtu_node_blackhole:ratio", "kconmon:pmtu_zone_blackhole:ratio":
		return "max(abs(kconmon:pair_pmtu_blackhole:ratio))"
	case "kconmon:node_loss:chronic24h":
		// minCoverage cannot be less than 1h (four aligned 15m points).
		return "max(count_over_time(kconmon:pair_loss:ratio_15m[24h:15m])) >= bool 4"
	case "kconmon:external_agent_down:bool":
		return `(count(kconmon_ng_node_agent{external="true"} or kconmon:external_agent_lost:bool) or vector(0)) and on () (kconmon_ng_node_agent{external="false",state="registered"} == 1)`
	case "kconmon:external_healthy:time", "kconmon:external_cluster:count":
		// stand.sh assigns no external targets. The ordinary agents must report.
		return `(count(kconmon_ng_external_results_total) or vector(0)) and on () (kconmon_ng_node_agent{external="false",state="registered"} == 1)`
	}
	return ""
}

func sparseEvidence(rec, expr string, query func(string) (string, bool)) (string, bool) {
	guard := sparseGuard(rec)
	if guard == "" || expr == "" {
		return "required", false
	}
	for _, check := range []struct{ name, q string }{
		{"guard", guard},
		{"expression", "count(" + expr + ") or vector(0)"},
	} {
		value, ok := query(check.q)
		if !ok || value != "0" {
			return fmt.Sprintf("%s value=%q valid=%t guard=%s", check.name, value, ok, guard), false
		}
	}
	return "empty expression and zero guard=" + guard, true
}

func TestSparseEvidence(t *testing.T) {
	for _, rec := range []string{"kconmon:pair_down_away:bool", "kconmon:pmtu_node_blackhole:ratio", "kconmon:pmtu_zone_blackhole:ratio", "kconmon:node_loss:chronic24h", "kconmon:external_agent_down:bool", "kconmon:external_healthy:time", "kconmon:external_cluster:count", "kconmon:pair_down:bool", "unknown"} {
		for _, tc := range []struct {
			guard, expr string
			want        bool
		}{
			{"0", "0", true}, {"", "0", false}, {"1", "0", false}, {"NaN", "0", false}, {"0", "1", false}, {"0", "", false},
		} {
			_, got := sparseEvidence(rec, "source", func(q string) (string, bool) {
				v := tc.guard
				switch q {
				case "count(source) or vector(0)":
					v = tc.expr
				case "":
					t.Fatal("empty guard")
				}
				return v, v != ""
			})
			if got != (tc.want && rec != "unknown" && rec != "kconmon:pair_down:bool") {
				t.Errorf("%s %+v got %v", rec, tc, got)
			}
		}
	}
}

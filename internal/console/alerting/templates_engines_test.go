package alerting

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// templateEngine runs one rule unit-test file in a directory that also holds the rules it names.
type templateEngine struct {
	name string
	bin  string
	args func(testFile string) []string
	// spec adapts the shared test file: vmalert-tool needs the group of every alert test, promtool
	// refuses the key.
	spec func(raw string) string
}

func templateEngines() []templateEngine {
	var out []templateEngine
	if bin, err := exec.LookPath("promtool"); err == nil {
		out = append(out, templateEngine{
			name: "promtool", bin: bin,
			args: func(f string) []string { return []string{"test", "rules", f} },
			spec: func(raw string) string { return raw },
		})
	}
	bin := os.Getenv("VMALERT_TOOL")
	if bin == "" {
		bin, _ = exec.LookPath("vmalert-tool")
	}
	if bin != "" {
		out = append(out, templateEngine{
			name: "vmalert-tool", bin: bin,
			args: func(f string) []string { return []string{"unittest", "--files=" + f} },
			spec: func(raw string) string {
				return strings.ReplaceAll(raw, "        alertname: ", "        groupname: console\n        alertname: ")
			},
		})
	}
	return out
}

// The templates' behaviour in real engines: promtool and vmalert-tool (VMALERT_TOOL or on PATH)
// evaluate the rendered expression against testdata/*.test.yaml. Skipped where neither is installed,
// except with KCONMON_RULE_ENGINES_REQUIRED=1 (CI's rules job), where a missing engine fails: a skip
// there would pass without anything having run.
func TestTemplateBehaviourInRuleEngines(t *testing.T) {
	engines := templateEngines()
	if os.Getenv("KCONMON_RULE_ENGINES_REQUIRED") == "1" && len(engines) != 2 {
		t.Fatalf("KCONMON_RULE_ENGINES_REQUIRED=1 but only %d of promtool and vmalert-tool are installed", len(engines))
	}
	if len(engines) == 0 {
		t.Skip("neither promtool nor vmalert-tool is installed")
	}
	for _, tc := range []struct {
		file, alert string
		rule        Rule
	}{
		{"agent_missing", "AgentMissing", Rule{Kind: KindAgentMissing}},
		{"pair_loss", "PairLoss", Rule{Kind: KindPairLoss, Params: map[string]any{"protocol": "udp", "thresholdPercent": 5.0}}},
		{"pair_loss_tcp", "PairLoss", Rule{Kind: KindPairLoss, Params: map[string]any{"protocol": "tcp", "thresholdPercent": 10.0}}},
	} {
		expr, err := NewRenderer(MetricPrefix).Render(tc.rule)
		if err != nil {
			t.Fatal(err)
		}
		quoted, err := json.Marshal(expr)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join("testdata", tc.file+".test.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		// The schema minimum and the bundle golden's own value: the template must do its own holding.
		for _, hold := range []string{"0s", "2m"} {
			rules := "groups:\n  - name: console\n    rules:\n      - alert: " + tc.alert + "\n        expr: " +
				string(quoted) + "\n        for: " + hold + "\n"
			for _, e := range engines {
				t.Run(tc.file+"/for"+hold+"/"+e.name, func(t *testing.T) {
					dir := t.TempDir()
					if werr := os.WriteFile(filepath.Join(dir, tc.file+".rules.yaml"), []byte(rules), 0o600); werr != nil {
						t.Fatal(werr)
					}
					if werr := os.WriteFile(filepath.Join(dir, tc.file+".test.yaml"), []byte(e.spec(string(raw))), 0o600); werr != nil {
						t.Fatal(werr)
					}
					cmd := exec.CommandContext(t.Context(), e.bin, e.args(tc.file+".test.yaml")...)
					cmd.Dir = dir
					if out, cerr := cmd.CombinedOutput(); cerr != nil {
						t.Fatalf("%s: %v\n%s", e.name, cerr, out)
					}
				})
			}
		}
	}
}

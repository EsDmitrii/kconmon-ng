package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestParseAgentScheduling(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantNil bool
		wantErr string
	}{
		{name: "absent", raw: "", wantNil: true},
		{name: "chart defaults", raw: `{"nodeSelector":{},"affinity":{},"tolerations":[{"operator":"Exists"}],"hostNetwork":false}`},
		{name: "everything null", raw: `{"nodeSelector":null,"affinity":null,"tolerations":null,"hostNetwork":false}`},
		{name: "toleration with seconds", raw: `{"tolerations":[{"key":"k","operator":"Equal","value":"v","effect":"NoExecute","tolerationSeconds":300}]}`},
		{name: "not JSON", raw: `{`, wantErr: AgentSchedulingEnv},
		{name: "two documents", raw: `{} {}`, wantErr: AgentSchedulingEnv},
		{name: "unknown key", raw: `{"nodeSelectors":{}}`, wantErr: "nodeSelectors"},
		{name: "unknown key in a toleration", raw: `{"tolerations":[{"operater":"Exists"}]}`, wantErr: "operater"},
		{name: "bad nodeSelector key", raw: `{"nodeSelector":{"Bad Key":"x"}}`, wantErr: "nodeSelector"},
		{name: "bad nodeSelector value", raw: `{"nodeSelector":{"k":"a b"}}`, wantErr: "nodeSelector"},
		{name: "bad affinity operator", raw: `{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":` +
			`{"nodeSelectorTerms":[{"matchExpressions":[{"key":"k","operator":"Like","values":["v"]}]}]}}}}`, wantErr: "affinity"},
		{name: "required affinity without terms", raw: `{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":` +
			`{"nodeSelectorTerms":[]}}}}`, wantErr: "affinity"},
		{name: "bad toleration operator", raw: `{"tolerations":[{"key":"k","operator":"Like"}]}`, wantErr: "toleration"},
		{name: "bad toleration effect", raw: `{"tolerations":[{"key":"k","operator":"Exists","effect":"NoRun"}]}`, wantErr: "toleration"},
		{name: "Exists with a value", raw: `{"tolerations":[{"key":"k","operator":"Exists","value":"v"}]}`, wantErr: "toleration"},
		{name: "no key needs Exists", raw: `{"tolerations":[{"operator":"Equal","value":"v"}]}`, wantErr: "toleration"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAgentScheduling(tc.raw)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("accepted %s", tc.raw)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error %q does not name %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("refused %s: %v", tc.raw, err)
			}
			if (got == nil) != tc.wantNil {
				t.Errorf("nil = %v, want %v", got == nil, tc.wantNil)
			}
		})
	}
}

func TestAgentSchedulingEligible(t *testing.T) {
	const required = `{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[` +
		`{"matchFields":[{"key":"metadata.name","operator":"In","values":["pinned"]}]},` +
		`{"matchExpressions":[{"key":"pool","operator":"In","values":["edge","core"]}]}]}}},"tolerations":[{"operator":"Exists"}]}`
	const preferredOnly = `{"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[` +
		`{"weight":1,"preference":{"matchExpressions":[{"key":"pool","operator":"In","values":["edge"]}]}}]}}}`
	const keyedToleration = `{"tolerations":[{"key":"dedicated","operator":"Equal","value":"x","effect":"NoSchedule"}]}`
	cases := []struct {
		name string
		raw  string
		node PresenceNode
		want bool
	}{
		{"terms are ORed: a matching field", required, pnode("pinned"), true},
		{"terms are ORed: a matching expression", required, pnode("n", labelled("pool", "core")), true},
		{"no term matches", required, pnode("n", labelled("pool", "batch")), false},
		{"preferred affinity never excludes", preferredOnly, pnode("n", labelled("pool", "core")), true},
		{"a keyed toleration covers its taint", keyedToleration, pnode("n", tainted("dedicated", corev1.TaintEffectNoSchedule)), true},
		{"a NoSchedule toleration does not cover NoExecute", keyedToleration,
			pnode("n", tainted("dedicated", corev1.TaintEffectNoExecute)), false},
		{"every taint must be tolerated", keyedToleration, pnode("n",
			tainted("dedicated", corev1.TaintEffectNoSchedule), tainted("other", corev1.TaintEffectNoSchedule)), false},
	}
	for _, tc := range cases {
		s := mustScheduling(t, tc.raw)
		if got := s.Eligible(&tc.node); got != tc.want {
			t.Errorf("%s: Eligible = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAgentSchedulingFromEnv(t *testing.T) {
	t.Setenv(AgentSchedulingEnv, "")
	if s, err := AgentSchedulingFromEnv(); s != nil || err != nil {
		t.Errorf("empty env: %v, %v; want nil, nil (2.5.2 hybrid)", s, err)
	}
	t.Setenv(AgentSchedulingEnv, `{"tolerations":[{"operator":"Exists"}]}`)
	if s, err := AgentSchedulingFromEnv(); s == nil || err != nil {
		t.Errorf("valid env: %v, %v", s, err)
	}
	t.Setenv(AgentSchedulingEnv, `{"tolerations":`)
	if _, err := AgentSchedulingFromEnv(); err == nil || !strings.Contains(err.Error(), AgentSchedulingEnv) {
		t.Errorf("invalid env: %v, want an error naming %s", err, AgentSchedulingEnv)
	}
}

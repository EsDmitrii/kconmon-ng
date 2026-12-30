package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
)

// AgentSchedulingEnv carries the agent DaemonSet's scheduling constraints to the controller, as JSON
// {nodeSelector, affinity, tolerations, hostNetwork}; the chart renders it from the same values as the
// DaemonSet. Unset means the 2.5.2 rule: every schedulable node expects an agent.
const AgentSchedulingEnv = "KCONMON_NG_AGENT_SCHEDULING"

// AgentScheduling decides which nodes the agent DaemonSet runs on, the way the DaemonSet controller
// does: required node affinity and nodeSelector, then NoSchedule and NoExecute taints against the
// pod's tolerations plus the ones the DaemonSet controller adds to every pod it creates.
type AgentScheduling struct {
	affinity    nodeaffinity.RequiredNodeAffinity
	tolerations []corev1.Toleration
}

type agentSchedulingSpec struct {
	NodeSelector map[string]string   `json:"nodeSelector"`
	Affinity     *corev1.Affinity    `json:"affinity"`
	Tolerations  []corev1.Toleration `json:"tolerations"`
	HostNetwork  bool                `json:"hostNetwork"`
}

// daemonSetTolerations are what the DaemonSet controller adds to every pod it creates
// (pkg/controller/daemon/util); hostNetwork pods also get network-unavailable.
func daemonSetTolerations(hostNetwork bool) []corev1.Toleration {
	t := []corev1.Toleration{
		{Key: corev1.TaintNodeNotReady, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
		{Key: corev1.TaintNodeUnreachable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
		{Key: corev1.TaintNodeDiskPressure, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodeMemoryPressure, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodePIDPressure, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: corev1.TaintNodeUnschedulable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
	}
	if hostNetwork {
		t = append(t, corev1.Toleration{
			Key: corev1.TaintNodeNetworkUnavailable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
		})
	}
	return t
}

// AgentSchedulingFromEnv reads AgentSchedulingEnv; nil without it.
func AgentSchedulingFromEnv() (*AgentScheduling, error) {
	return ParseAgentScheduling(os.Getenv(AgentSchedulingEnv))
}

/*
ParseAgentScheduling reads the constraints the chart rendered; "" is nil (no constraints known). It
refuses what the apiserver would refuse in a pod spec: a wrong set of constraints marks real nodes
not_expected and hides their missing agent.
*/
func ParseAgentScheduling(raw string) (*AgentScheduling, error) {
	if raw == "" {
		return nil, nil
	}
	var spec agentSchedulingSpec
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("%s: %w", AgentSchedulingEnv, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: more than one JSON document", AgentSchedulingEnv)
	}
	if _, err := labels.ValidatedSelectorFromSet(spec.NodeSelector); err != nil {
		return nil, fmt.Errorf("%s: nodeSelector: %w", AgentSchedulingEnv, err)
	}
	if a := spec.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		required := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if len(required.NodeSelectorTerms) == 0 {
			return nil, fmt.Errorf("%s: affinity: required node affinity without nodeSelectorTerms", AgentSchedulingEnv)
		}
		if _, err := nodeaffinity.NewNodeSelector(required); err != nil {
			return nil, fmt.Errorf("%s: affinity: %w", AgentSchedulingEnv, err)
		}
	}
	for i := range spec.Tolerations {
		if err := validateToleration(&spec.Tolerations[i]); err != nil {
			return nil, fmt.Errorf("%s: toleration %d: %w", AgentSchedulingEnv, i, err)
		}
	}
	return &AgentScheduling{
		affinity:    nodeaffinity.NewRequiredNodeAffinity(spec.NodeSelector, spec.Affinity),
		tolerations: append(slices.Clone(spec.Tolerations), daemonSetTolerations(spec.HostNetwork)...),
	}, nil
}

func validateToleration(t *corev1.Toleration) error {
	switch t.Operator {
	case "", corev1.TolerationOpEqual, corev1.TolerationOpLt, corev1.TolerationOpGt:
		if t.Key == "" {
			return fmt.Errorf("operator %q needs a key; only Exists matches every taint", t.Operator)
		}
	case corev1.TolerationOpExists:
		if t.Value != "" {
			return errors.New("operator Exists takes no value")
		}
	default:
		return fmt.Errorf("unknown operator %q", t.Operator)
	}
	switch t.Effect {
	case "", corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
		return nil
	default:
		return fmt.Errorf("unknown effect %q", t.Effect)
	}
}

// Eligible reports whether the DaemonSet would place an agent pod on n; cordoning is the caller's.
func (s *AgentScheduling) Eligible(n *PresenceNode) bool {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: n.Name, Labels: n.Labels},
		Spec:       corev1.NodeSpec{Taints: n.Taints},
	}
	if ok, err := s.affinity.Match(node); err != nil || !ok {
		return false
	}
	// Comparison operators: the apiserver only admits them where the feature is on.
	_, untolerated := corev1helpers.FindMatchingUntoleratedTaint(logr.Discard(), n.Taints, s.tolerations,
		func(t *corev1.Taint) bool {
			return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
		}, true)
	return !untolerated
}

// agentExpected is whether n expects an agent pod it does not have: schedulable, and eligible when
// the constraints are known.
func agentExpected(n *PresenceNode, s *AgentScheduling) bool {
	return n.Schedulable && (s == nil || s.Eligible(n))
}

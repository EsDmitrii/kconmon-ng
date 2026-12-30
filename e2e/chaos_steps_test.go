//go:build e2e

package e2e

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// These are second events during a single outage. Keep observing both
// engines while the step runs and fail the run if the step did not happen.
type chaosStep func(*chaosStand, *chaosFault) error

func duringFault(f *chaosFault, at time.Duration, name string, step chaosStep) *chaosFault {
	inject, restore := f.inject, f.restore
	f.Mechanism += fmt.Sprintf("; at +%s: %s", at, name)
	f.inject = func(s *chaosStand, f *chaosFault) error {
		if err := inject(s, f); err != nil {
			return err
		}
		f.after(at, func() {
			f.act("start "+name, nil)
			err := step(s, f)
			f.act("finish "+name, err)
			if err != nil {
				f.save("step_error", err.Error())
			} else {
				f.save("step_done", name)
			}
		})
		return nil
	}
	f.restore = func(s *chaosStand, f *chaosFault) error {
		f.cancelSteps()
		err := restore(s, f)
		if f.saved("step_done") == "" {
			return errors.Join(err, fmt.Errorf("%s did not complete: %s", name, f.saved("step_error")))
		}
		return err
	}
	return f
}

func cordon(s *chaosStand, f *chaosFault) error {
	out, err := s.kubectl("cordon", f.Victims[0])
	f.act(out, err)
	return err
}

func cordonedHang(victim string, before bool) *chaosFault {
	f := faultHang(victim)
	if before {
		// history/planned-reboot-cordoned-no-deregister: poll throughout the advance notice.
		f.prepare, f.lead = cordon, 4*time.Minute
	} else {
		f = duringFault(f, 10*time.Minute, "late cordon", cordon)
	}
	restore := f.restore
	f.restore = func(s *chaosStand, f *chaosFault) error {
		var err error
		if f.injected(victim) {
			err = restore(s, f)
		}
		out, undo := s.kubectl("uncordon", victim)
		f.act(out, undo)
		return errors.Join(err, undo)
	}
	return f
}

func rolloutControllers(s *chaosStand, f *chaosFault) error {
	const deploy = "deployment/kconmon-ng-controller"
	pods := func() (string, error) {
		return s.kubectl("-n", standNamespace, "get", "pods", "-l", "app.kubernetes.io/component=controller", "-o", "jsonpath={.items[*].metadata.name}")
	}
	old, err := pods()
	if err != nil {
		return err
	}
	f.save("controllers_before", old)
	if len(strings.Fields(old)) != 2 {
		return fmt.Errorf("expected two controller pods, got %q", old)
	}
	if _, err = s.kubectl("-n", standNamespace, "rollout", "restart", deploy); err != nil {
		return err
	}
	for end := time.Now().Add(5 * time.Minute); time.Now().Before(end); {
		_, err = s.kubectl("-n", standNamespace, "rollout", "status", deploy, "--timeout=45s")
		if err == nil {
			now, e := pods()
			if e != nil {
				return e
			}
			f.save("controllers_after", now)
			if len(strings.Fields(now)) == 2 && !strings.Contains(now, strings.Fields(old)[0]) && !strings.Contains(now, strings.Fields(old)[1]) {
				return nil
			}
		}
		time.Sleep(3 * time.Second)
	}
	if err != nil {
		return fmt.Errorf("controller rollout incomplete: %w", err)
	}
	return errors.New("controller rollout incomplete")
}

const lossHandle = "8abc:"

func clearBurst(s *chaosStand, node string) error {
	out, err := s.nodeSh(node, "tc qdisc show dev eth0")
	if err != nil || !strings.Contains(out, "netem "+lossHandle) {
		return err
	}
	_, err = s.nodeSh(node, "tc qdisc del dev eth0 root handle "+lossHandle)
	return err
}

func burstLoss(node string) *chaosFault {
	f := &chaosFault{Kind: "bursty-loss", Victims: []string{node}, Mechanism: "netem loss 8% on eth0 for 210s every 9m", verifyBudget: time.Minute}
	f.inject = func(s *chaosStand, f *chaosFault) error {
		toggle := func(on bool) error {
			var err error
			if on {
				_, err = s.nodeSh(node, "tc qdisc add dev eth0 root handle "+lossHandle+" netem loss 8%")
			} else {
				stats, e := s.nodeSh(node, "tc -s qdisc show dev eth0")
				f.act(stats, e)
				err = errors.Join(e, clearBurst(s, node))
			}
			f.act(fmt.Sprintf("loss on=%t", on), err)
			if err != nil {
				f.save("burst_error", err.Error())
			}
			return err
		}
		if err := toggle(true); err != nil {
			return err
		}
		f.injectedAt(node, time.Now())
		// toggle records scheduled failures in burst_error for verify.
		for i := range 5 {
			at := time.Duration(i) * 9 * time.Minute
			if i > 0 {
				f.after(at, func() { _ = toggle(true) })
			}
			f.after(at+210*time.Second, func() { _ = toggle(false) })
		}
		return nil
	}
	f.verify = func(s *chaosStand, f *chaosFault) (bool, string) {
		out, err := s.nodeSh(node, "tc -s qdisc show dev eth0")
		return err == nil && strings.Contains(out, "netem "+lossHandle) && strings.Contains(out, "loss 8%"), out
	}
	f.restore = func(s *chaosStand, f *chaosFault) error {
		f.cancelSteps()
		err := clearBurst(s, node)
		if msg := f.saved("burst_error"); msg != "" {
			return errors.Join(err, errors.New(msg))
		}
		return err
	}
	f.verifyRestored = reachable
	return f
}

// Stop just the engine container, preserving the Pod and the Prometheus
// data volume. A replacement container ID proves kubelet restarted it.
func engineID(s *chaosStand, engine string) (string, error) {
	out, err := s.docker("exec", s.observer(), "crictl", "ps", "-q", "--name", "^"+engine+"$")
	if err != nil {
		return "", err
	}
	if len(strings.Fields(out)) != 1 {
		return "", fmt.Errorf("expected one running %s, got %q", engine, out)
	}
	return out, nil
}

func restartEngine(engine string) chaosStep {
	return func(s *chaosStand, f *chaosFault) error {
		id, err := engineID(s, engine)
		if err != nil {
			return err
		}
		f.save("container_before", id)
		if _, err = s.docker("exec", s.observer(), "crictl", "stop", "-t", "10", id); err != nil {
			return err
		}
		for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); {
			now, e := engineID(s, engine)
			if e == nil && now != id {
				f.save("container_after", now)
				return nil
			}
			time.Sleep(2 * time.Second)
		}
		return fmt.Errorf("%s container did not restart", engine)
	}
}

// Only vmalert's remote writer uses the second service port. Work in
// that pod's network namespace before kube-proxy translates the port.
// The datasource, remote read and vmagent's write path all stay on 8429.
func writerRule(s *chaosStand, op string) (string, error) {
	id, err := engineID(s, "vmalert")
	if err != nil {
		return "", err
	}
	pid, err := s.docker("exec", s.observer(), "crictl", "inspect", "--output", "go-template", "--template", "{{.info.pid}}", id)
	if err != nil {
		return "", err
	}
	args := []string{"exec", s.observer(), "nsenter", "-t", pid, "-n", "iptables", "-w", op, "OUTPUT"}
	if op == "-L" {
		args = append(args, "-n", "-v", "-x")
	} else {
		args = append(args, "-p", "tcp", "--dport", "18429", "-m", "comment", "--comment", "kconmon-chaos-write", "-j", "REJECT", "--reject-with", "tcp-reset")
	}
	return s.docker(args...)
}

func cutWriter(s *chaosStand, f *chaosFault) error {
	if _, err := writerRule(s, "-I"); err != nil {
		return err
	}
	f.act("blocked vmalert remote write", nil)
	time.Sleep(5 * time.Minute)
	out, err := writerRule(s, "-L")
	_, undo := writerRule(s, "-D")
	f.act("restored vmalert remote write", undo)
	f.save("writer_counters", out)
	if err != nil || undo != nil {
		return errors.Join(err, undo)
	}
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "kconmon-chaos-write") && strings.Fields(line)[0] != "0" {
			return nil
		}
	}
	return errors.New("no vmalert writes rejected")
}

// catalogue/13-ingress-cut supplies the page and recovery windows.
// node/prometheus-restart-during-hang supplies the restart offset.
// No simulator event models the vmalert process or the remote writer.
func engineOutage(name, engine string, step chaosStep, slot int) chaosScenario {
	return chaosScenario{name: name, continuity: true, hold: 20 * time.Minute,
		plan: func(s *chaosStand, rep int) (*chaosFault, string, error) {
			f := faultIngress(pick(s.plainWorkers(), rep+slot))
			return duringFault(f, 12*time.Minute, name, step), engine + " during NodeNetworkDown", nil
		},
		expect: func(_ *chaosStand, f *chaosFault) []chaosExpect {
			return []chaosExpect{{Alert: "NodeNetworkDown", Labels: map[string]string{"node": f.Victims[0], "scope": "node", "severity": "critical"}, window: winNND, clear15: 2 * time.Minute, clear60: 5 * time.Minute}}
		}}
}

// A second page is already an error in judge. Also reject a missing first
// page at the step or a restart without another observed firing evaluation.
func checkContinuity(f *chaosFault, o *observer) bool {
	var start, finish time.Time
	f.mu.Lock()
	for _, a := range f.Actions {
		if strings.HasPrefix(a.What, "start ") {
			start = a.At
		}
		if strings.HasPrefix(a.What, "finish ") {
			finish = a.At
		}
	}
	f.mu.Unlock()
	for _, a := range o.alerts {
		if a.Alert != "NodeNetworkDown" || a.Labels["node"] != f.Victims[0] {
			continue
		}
		for _, tr := range a.Transitions {
			if tr.State == "firing" && tr.Seen.Before(start) && !finish.IsZero() && a.lastFiring.After(finish) && f.saved("step_done") != "" {
				f.save(o.engine.Name+"_active_before", tr.ActiveAt.UTC().Format(time.RFC3339Nano))
				f.save(o.engine.Name+"_active_after", a.lastActiveAt.UTC().Format(time.RFC3339Nano))
				return true
			}
		}
	}
	return false
}

// The short split must heal before the 60s page. The derived hold used for
// long outages would silently turn it into a different scenario.
func TestChaosStepDurations(t *testing.T) {
	r := chaosRunner{engines: []*chaosEngine{{Resolution: 15 * time.Second}, {Resolution: time.Minute}}}
	for name, want := range map[string]time.Duration{"zone-short": 3 * time.Minute, "bursty-loss": 40 * time.Minute, "vmalert-write-cut": 20 * time.Minute} {
		sc := chaosScenarios[name]
		if got := r.hold(sc, []chaosExpect{{window: winNND}}); got != want {
			t.Errorf("%s hold %s, want %s", name, got, want)
		}
	}
}

func TestChaosStepContinuity(t *testing.T) {
	start := time.Now()
	f := &chaosFault{Victims: []string{"worker"}, Actions: []chaosAction{{At: start, What: "start restart"}, {At: start.Add(time.Minute), What: "finish restart"}}}
	f.save("step_done", "restart")
	a := &alertTrack{Alert: "NodeNetworkDown", Labels: map[string]string{"node": "worker"}, Transitions: []alertTransition{{State: "firing", Seen: start.Add(-time.Minute)}}}
	o := newObserver(&chaosEngine{Name: "vmalert"})
	o.alerts["node"] = a
	if checkContinuity(f, o) {
		t.Error("confirmed with no sample after restart")
	}
	a.lastFiring = start.Add(2 * time.Minute)
	if !checkContinuity(f, o) {
		t.Error("missed continuous firing")
	}
	a.Transitions[0].Seen = a.lastFiring
	if checkContinuity(f, o) {
		t.Error("confirmed with no page before restart")
	}
}

package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

/*
DNS lookups run once a second by default (card target, owner call 3 of 15.11): at 12 lookups a minute
DNSChecksFailing cannot tell a failure share under its threshold from one over it. The timeout stays
under the interval so the defaults load without a warning; an in-cluster lookup slower than 900ms is a
degraded resolver (coordinator ruling, 15.11). The binary and the
chart both carry the default; TestChartCheckerTimingMatchesBinaryDefaults keeps them equal, this one
keeps the value.
*/
func TestDNSIntervalDefault(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "charts", "kconmon-ng", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Config struct {
			Checkers struct {
				DNS struct {
					Interval string `yaml:"interval"`
					Timeout  string `yaml:"timeout"`
				} `yaml:"dns"`
			} `yaml:"checkers"`
		} `yaml:"config"`
	}
	if err = yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("values.yaml: %v", err)
	}
	chart, err := time.ParseDuration(values.Config.Checkers.DNS.Interval)
	if err != nil {
		t.Fatalf("config.checkers.dns.interval %q: %v", values.Config.Checkers.DNS.Interval, err)
	}
	chartTimeout, err := time.ParseDuration(values.Config.Checkers.DNS.Timeout)
	if err != nil {
		t.Fatalf("config.checkers.dns.timeout %q: %v", values.Config.Checkers.DNS.Timeout, err)
	}
	for _, tc := range []struct {
		where string
		got   time.Duration
		want  time.Duration
	}{
		{"DefaultConfig().Checkers.DNS.Interval", DefaultConfig().Checkers.DNS.Interval, time.Second},
		{"values.yaml config.checkers.dns.interval", chart, time.Second},
		{"DefaultConfig().Checkers.DNS.Timeout", DefaultConfig().Checkers.DNS.Timeout, 900 * time.Millisecond},
		{"values.yaml config.checkers.dns.timeout", chartTimeout, 900 * time.Millisecond},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %s, want %s", tc.where, tc.got, tc.want)
		}
	}
}

/*
The default DNS host is rooted, so the resolver sends it alone instead of trying the Pod's search
suffixes first, and it carries this cluster's domain: checkers.dns.clusterDomain, else the
svc.<domain> entry the kubelet writes into the search list, else cluster.local. A name the operator
wrote is kept exactly as written (owner decision 15.11).
*/
func TestDNSDefaultHostIsRootedInTheClusterDomain(t *testing.T) {
	if got, want := DefaultConfig().Checkers.DNS.Hosts, []string{"kubernetes.default.svc.cluster.local."}; !slices.Equal(got, want) {
		t.Errorf("DefaultConfig().Checkers.DNS.Hosts = %q, want %q", got, want)
	}

	dir := t.TempDir()
	kubelet := filepath.Join(dir, "kubelet")
	node := filepath.Join(dir, "node")
	if err := os.WriteFile(kubelet, []byte("search monitoring.svc.corp.example svc.corp.example corp.example\n"+
		"nameserver 10.96.0.10\noptions ndots:5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(node, []byte("nameserver 10.0.0.2\nsearch eu-central-1.compute.internal\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nsSvc := filepath.Join(dir, "ns-svc")
	if err := os.WriteFile(nsSvc, []byte("search svc.svc.corp.example svc.corp.example corp.example\n"+
		"nameserver 10.96.0.10\noptions ndots:5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	noNamespace := filepath.Join(dir, "no-namespace")
	if err := os.WriteFile(noNamespace, []byte("search svc.corp.example corp.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dns := func(body string) string { return "checkers:\n  dns:\n    enabled: true\n" + body }

	for _, tc := range []struct {
		name, resolv, config string
		want                 []string
	}{
		{"kubelet search list", kubelet, "", []string{"kubernetes.default.svc.corp.example."}},
		{"empty hosts list", kubelet, dns("    hosts: []\n"), []string{"kubernetes.default.svc.corp.example."}},
		{"release namespace called svc", nsSvc, "", []string{"kubernetes.default.svc.corp.example."}},
		{"search list without a namespace entry", noNamespace, "", []string{"kubernetes.default.svc.corp.example."}},
		{"configured domain", kubelet, dns("    clusterDomain: other.example\n"), []string{"kubernetes.default.svc.other.example."}},
		{"configured domain with outer dots", node, dns("    clusterDomain: .other.example.\n"), []string{"kubernetes.default.svc.other.example."}},
		{"node resolv.conf", node, "", []string{"kubernetes.default.svc.cluster.local."}},
		{"no resolv.conf", filepath.Join(dir, "absent"), "", []string{"kubernetes.default.svc.cluster.local."}},
		{"configured name as written", kubelet, dns("    hosts: [kubernetes.default.svc.cluster.local]\n"),
			[]string{"kubernetes.default.svc.cluster.local"}},
		{"configured names as written, domain ignored", kubelet,
			dns("    clusterDomain: other.example\n    hosts: [example.com., kubernetes.default]\n"),
			[]string{"example.com.", "kubernetes.default"}},
		{"disabled block stays as written", kubelet, "checkers:\n  dns:\n    enabled: false\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := NewLoader(writeConfig(t, tc.config))
			l.resolvConf = tc.resolv
			if err := l.Load(); err != nil {
				t.Fatal(err)
			}
			if got := l.Get().Checkers.DNS.Hosts; !slices.Equal(got, tc.want) {
				t.Errorf("checkers.dns.hosts = %q, want %q", got, tc.want)
			}
		})
	}

	l := NewLoader(writeConfig(t, dns("    clusterDomain: corp example\n")))
	l.resolvConf = kubelet
	if err := l.Load(); err == nil || !strings.Contains(err.Error(), "checkers.dns.clusterDomain") {
		t.Errorf("clusterDomain with a blank: err = %v, want a checkers.dns.clusterDomain refusal", err)
	}
}

/*
The chart leaves hosts empty, so the agent builds the default; a 2.5.2 values file (what --reuse-values
renders over) still names kubernetes.default.svc.cluster.local and 5s, and both stay as given.
*/
func TestChartDNSHostDefaultAndReusedValues(t *testing.T) {
	helm := helmBinary(t)
	resolv := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(resolv, []byte("search kconmon.svc.corp.example svc.corp.example corp.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join("..", "..", "charts", "kconmon-ng")
	for _, tc := range []struct {
		name     string
		args     []string
		hosts    []string
		interval time.Duration
	}{
		{"chart defaults", nil, []string{"kubernetes.default.svc.corp.example."}, time.Second},
		{"2.5.2 values", []string{"-f", filepath.Join("..", "..", "hack", "alert-sim", "baseline", "values-2.5.2.yaml")},
			[]string{"kubernetes.default.svc.cluster.local"}, 5 * time.Second},
		{"clusterDomain value", []string{"--set", "config.checkers.dns.clusterDomain=other.example"},
			[]string{"kubernetes.default.svc.other.example."}, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.CommandContext(t.Context(), helm, append([]string{"template", chart}, tc.args...)...).CombinedOutput()
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, out)
			}
			l := NewLoader(writeConfig(t, extractConfigMapConfig(t, string(out))))
			l.resolvConf = resolv
			if err := l.Load(); err != nil {
				t.Fatal(err)
			}
			d := l.Get().Checkers.DNS
			if !slices.Equal(d.Hosts, tc.hosts) || d.Interval != tc.interval {
				t.Errorf("hosts %q every %s, want %q every %s", d.Hosts, d.Interval, tc.hosts, tc.interval)
			}
		})
	}
}

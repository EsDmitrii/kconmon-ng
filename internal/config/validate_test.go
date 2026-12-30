package config

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// pristineSlogDefault is slog's built-in logger as the process starts, before any test replaces it.
var pristineSlogDefault = slog.Default()

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog routes the default slog logger into a buffer until the test ends.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func TestDefaultConfigLoadsWithoutWarnings(t *testing.T) {
	logs := captureLog(t)
	if err := NewLoader("").Load(); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); strings.Contains(out, "level=WARN") {
		t.Fatalf("the default config logs a warning about itself:\n%s", out)
	}
}

func TestSetupLoggerIsCaseInsensitive(t *testing.T) {
	prev, prevLevel := slog.Default(), logLevel.Level()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		logLevel.Set(prevLevel)
	})

	SetupLogger("DEBUG", "TEXT")
	if !slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		t.Error("logLevel DEBUG passed validation but debug logging is off")
	}
	if _, ok := slog.Default().Handler().(*slog.TextHandler); !ok {
		t.Errorf("logFormat TEXT passed validation but the handler is %T", slog.Default().Handler())
	}
}

func TestLoadNormalizesLogLevelAndFormatCase(t *testing.T) {
	loader := NewLoader(writeConfig(t, "logLevel: DEBUG\nlogFormat: Text\n"))
	if err := loader.Load(); err != nil {
		t.Fatal(err)
	}
	cfg := loader.Get()
	if cfg.LogLevel != "debug" || cfg.LogFormat != "text" {
		t.Fatalf("logLevel/logFormat = %q/%q, want debug/text", cfg.LogLevel, cfg.LogFormat)
	}
}

func TestDecodeRefusesSecondYAMLDocument(t *testing.T) {
	loader := NewLoader(writeConfig(t, "httpPort: 8081\n---\nbogusKey: 1\nhttpPort: 1\n"))
	err := loader.Load()
	if err == nil || !strings.Contains(err.Error(), "single YAML document") {
		t.Fatalf("a second YAML document must be refused, got err=%v", err)
	}

	for _, content := range []string{"---\nhttpPort: 8081\n", "httpPort: 8081\n---\n", "httpPort: 8081\n...\n"} {
		loader := NewLoader(writeConfig(t, content))
		if err := loader.Load(); err != nil {
			t.Errorf("%q: a single document with markers must load, got %v", content, err)
			continue
		}
		if got := loader.Get().HTTPPort; got != 8081 {
			t.Errorf("%q: httpPort = %d, want 8081", content, got)
		}
	}
}

func TestValidationGaps(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(*Config)
		wantErr bool
	}{
		{"metricsPrefix empty", func(c *Config) { c.MetricsPrefix = "" }, true},
		{"metricsPrefix leading digit", func(c *Config) { c.MetricsPrefix = "1abc" }, true},
		{"metricsPrefix with dash", func(c *Config) { c.MetricsPrefix = "kconmon-ng" }, true},
		{"metricsPrefix with dot", func(c *Config) { c.MetricsPrefix = "kconmon.ng" }, true},
		{"metricsPrefix leading underscore", func(c *Config) { c.MetricsPrefix = "_kconmon" }, true},
		{"metricsPrefix custom", func(c *Config) { c.MetricsPrefix = "custom_prefix2" }, false},
		{"metricsPrefix mixed case", func(c *Config) { c.MetricsPrefix = "KConMon" }, false},

		{"dns resolver port above 65535", func(c *Config) { c.Checkers.DNS.Resolvers = []string{"1.1.1.1:99999"} }, true},
		{"dns resolver negative port", func(c *Config) { c.Checkers.DNS.Resolvers = []string{"1.1.1.1:-5"} }, true},
		{"dns resolver port zero", func(c *Config) { c.Checkers.DNS.Resolvers = []string{"1.1.1.1:0"} }, true},
		{"dns resolver port 5353", func(c *Config) { c.Checkers.DNS.Resolvers = []string{"1.1.1.1:5353"} }, false},
		{"dns resolver bracketed ipv6", func(c *Config) { c.Checkers.DNS.Resolvers = []string{"[2001:db8::1]:53"} }, false},

		{"http expectStatus 1000", httpTarget(HTTPTarget{ExpectStatus: 1000}), true},
		{"http expectStatus 20", httpTarget(HTTPTarget{ExpectStatus: 20}), true},
		{"http expectStatus negative", httpTarget(HTTPTarget{ExpectStatus: -1}), true},
		{"http expectStatus 404", httpTarget(HTTPTarget{ExpectStatus: 404}), false},
		{"http method with spaces", httpTarget(HTTPTarget{Method: "G E T"}), true},
		{"http method HEAD", httpTarget(HTTPTarget{Method: "HEAD"}), false},
		{"http bodyPattern not a regexp", httpTarget(HTTPTarget{BodyPattern: "(["}), true},
		{"http bodyPattern regexp", httpTarget(HTTPTarget{BodyPattern: `^ok\s*$`}), false},

		{"udp packets 101", func(c *Config) { c.Checkers.UDP.Packets = 101 }, true},
		{"udp packets 1e6", func(c *Config) { c.Checkers.UDP.Packets = 1_000_000 }, true},
		{"udp packets 100", func(c *Config) { c.Checkers.UDP.Packets = 100 }, false},
		{"mtr cooldown zero", func(c *Config) { c.Checkers.MTR.Cooldown = 0 }, true},
		{"mtr cooldown negative", func(c *Config) { c.Checkers.MTR.Cooldown = -time.Second }, true},
		{"mtr cooldown 1s", func(c *Config) { c.Checkers.MTR.Cooldown = time.Second }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tt.modify(cfg)
			err := NewLoader("").validate(cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func httpTarget(target HTTPTarget) func(*Config) {
	return func(c *Config) {
		target.URL = "https://example.com/healthz"
		c.Checkers.HTTP.Enabled = true
		c.Checkers.HTTP.Targets = []HTTPTarget{target}
	}
}

// mode (KCONMON_NG_MODE) is read by nothing; it still parses so an old config keeps loading, and a
// warning says so.
func TestModeKeyLoadsAndWarnsItIsIgnored(t *testing.T) {
	logs := captureLog(t)
	loader := NewLoader(writeConfig(t, "mode: agent\n"))
	if err := loader.Load(); err != nil {
		t.Fatalf("a config that sets mode must keep loading: %v", err)
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "mode") {
		t.Fatalf("mode is ignored and must say so, got:\n%s", out)
	}
}

// observability.otel is read by nothing either: no tracer is ever created.
func TestObservabilityOTelLoadsAndWarnsItIsIgnored(t *testing.T) {
	logs := captureLog(t)
	loader := NewLoader(writeConfig(t, "observability:\n  otel:\n    enabled: true\n    endpoint: collector:4317\n"))
	if err := loader.Load(); err != nil {
		t.Fatalf("a config that sets observability.otel must keep loading: %v", err)
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "observability.otel") {
		t.Fatalf("observability.otel is ignored and must say so, got:\n%s", out)
	}
}

// The refusal quotes the value as the operator wrote it, so a search of the config finds it.
func TestLogLevelAndFormatErrorsQuoteTheValueAsWritten(t *testing.T) {
	for _, tc := range []struct{ yaml, want string }{
		{"logLevel: WARNING\n", `"WARNING"`},
		{"logFormat: YAML\n", `"YAML"`},
	} {
		err := NewLoader(writeConfig(t, tc.yaml)).Load()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: Load error = %v, want one quoting %s", tc.yaml, err, tc.want)
		}
	}
}

// Every checker refusal names its key by the full YAML path, the way the rest of validation does.
func TestCheckerRefusalsNameTheFullKeyPath(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(*Config)
		want    string
		notWant string
	}{
		{"udp packets", func(c *Config) { c.Checkers.UDP.Packets = 0 }, "checkers.udp.packets must be", ""},
		{"udp probeTimeout", func(c *Config) { c.Checkers.UDP.ProbeTimeout = 0 }, "checkers.udp.probeTimeout must be", ""},
		{"udp packetGap", func(c *Config) { c.Checkers.UDP.PacketGap = -time.Millisecond }, "checkers.udp.packetGap must be", ""},
		{"pmtu size", func(c *Config) { c.Checkers.PMTU.Size = 100 }, "checkers.pmtu.size must be", ""},
		{"mtr maxHops", func(c *Config) { c.Checkers.MTR.MaxHops = 65 }, "checkers.mtr.maxHops must be between 1 and 64", ""},
		{"mtr cooldown", func(c *Config) { c.Checkers.MTR.Cooldown = 0 }, "checkers.mtr.cooldown must be", ""},
		{"tcp interval", func(c *Config) { c.Checkers.TCP.Interval = 0 }, "checkers.tcp.interval must be", ""},
		{"tcp timeout", func(c *Config) { c.Checkers.TCP.Timeout = 0 }, "checkers.tcp.timeout must be", ""},
		{"dns hosts", func(c *Config) { c.Checkers.DNS.Hosts = nil }, "checkers.dns.hosts must not be empty", ""},
		{"dns host", func(c *Config) { c.Checkers.DNS.Hosts = []string{" "} }, "checkers.dns.hosts[0] must not be empty", ""},
		{"dns resolver", func(c *Config) { c.Checkers.DNS.Resolvers = []string{"1.1.1.1:0"} }, "checkers.dns.resolvers[0]", ""},
		{"http targets", func(c *Config) { c.Checkers.HTTP.Enabled = true }, "checkers.http.targets must not be empty", ""},
		{"http expectStatus", httpTarget(HTTPTarget{ExpectStatus: 20}), "checkers.http.targets[0].expectStatus", ""},
		{"http bodyPattern", httpTarget(HTTPTarget{BodyPattern: "(["}), "checkers.http.targets[0].bodyPattern", ""},
		// The method is quoted once, without the stdlib's own copy of it.
		{"http method", httpTarget(HTTPTarget{Method: "G E T"}),
			`checkers.http.targets[0].method "G E T" is not a valid HTTP method`, "net/http"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.modify(cfg)
			err := NewLoader("").validate(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate() error = %v, want one containing %q", err, tc.want)
			}
			if tc.notWant != "" && strings.Contains(err.Error(), tc.notWant) {
				t.Errorf("validate() error = %v, must not contain %q", err, tc.notWant)
			}
		})
	}
}

// main calls Load before SetupLogger. Until then startup warnings go through a logger built from the
// config being loaded, honouring its logLevel and logFormat, not slog's built-in text logger on stderr.
func TestStartupWarningsHonourLogLevelAndFormat(t *testing.T) {
	prevLogger, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(pristineSlogDefault)
	t.Cleanup(func() {
		slog.SetDefault(prevLogger)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	load := func(level string) (stdout, builtin string) {
		t.Helper()
		var builtinOut syncBuffer
		log.SetOutput(&builtinOut)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		realStdout := os.Stdout
		os.Stdout = w
		loadErr := NewLoader(writeConfig(t, "logLevel: "+level+"\nlogFormat: json\n"+
			"checkers:\n  dns:\n    timeout: 5s\n")).Load()
		os.Stdout = realStdout
		_ = w.Close()
		out, _ := io.ReadAll(r)
		_ = r.Close()
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		return string(out), builtinOut.String()
	}

	stdout, builtin := load("warn")
	if builtin != "" {
		t.Errorf("a startup warning went through slog's built-in text logger:\n%s", builtin)
	}
	if !strings.Contains(stdout, `"level":"WARN"`) || !strings.Contains(stdout, `"checker":"dns"`) {
		t.Errorf("with logFormat json the startup warning must be a JSON line on stdout, got:\n%s", stdout)
	}

	stdout, builtin = load("error")
	if stdout != "" || builtin != "" {
		t.Errorf("logLevel error must silence startup warnings, got stdout %q, built-in logger %q", stdout, builtin)
	}
}

// An interval below 100ms (a 5ns typo for 5s) is refused: the checkers block is hot, so it would
// reach every agent at once, and a reload that refuses it keeps the running config.
func TestLoadRefusesACheckerIntervalBelowTheFloor(t *testing.T) {
	for _, name := range []string{"tcp", "udp", "icmp", "pmtu", "dns", "http"} {
		for _, tc := range []struct {
			interval string
			wantErr  bool
		}{{"5ns", true}, {"99ms", true}, {"100ms", false}} {
			timeout := "50ms"
			if name == "pmtu" {
				timeout = "20ms" // the search needs 4 x timeout inside the interval
			}
			yaml := fmt.Sprintf("checkers:\n  %s:\n    enabled: true\n    interval: %s\n    %s: %s\n", name, tc.interval, timeoutKey(name), timeout)
			if name == "udp" {
				yaml += "    packetGap: 0s\n"
			}
			if name == "http" {
				yaml += "    targets:\n      - url: https://example.com/healthz\n"
			}
			err := NewLoader(writeConfig(t, yaml)).Load()
			if tc.wantErr && (err == nil || !strings.Contains(err.Error(), "checkers."+name+".interval")) {
				t.Errorf("%s interval %s: Load error = %v, want one naming checkers.%s.interval", name, tc.interval, err, name)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("%s interval %s: Load error = %v, want none", name, tc.interval, err)
			}
		}
	}
}

// timeoutKey is the key that holds a checker's deadline: udp has one per burst since 3.0.0.
func timeoutKey(checker string) string {
	if checker == "udp" {
		return "probeTimeout"
	}
	return "timeout"
}

// A timeout below 1ms is refused for the same reason: it fails every probe.
func TestLoadRefusesACheckerTimeoutBelowTheFloor(t *testing.T) {
	for _, name := range []string{"tcp", "udp", "icmp", "pmtu", "dns", "http"} {
		for _, tc := range []struct {
			timeout string
			wantErr bool
		}{{"5ns", true}, {"1us", true}, {"999us", true}, {"1ms", false}} {
			key := timeoutKey(name)
			yaml := fmt.Sprintf("checkers:\n  %s:\n    enabled: true\n    interval: 10s\n    %s: %s\n", name, key, tc.timeout)
			if name == "http" {
				yaml += "    targets:\n      - url: https://example.com/healthz\n"
			}
			err := NewLoader(writeConfig(t, yaml)).Load()
			if tc.wantErr && (err == nil || !strings.Contains(err.Error(), "checkers."+name+"."+key)) {
				t.Errorf("%s %s %s: Load error = %v, want one naming checkers.%s.%s", name, key, tc.timeout, err, name, key)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("%s timeout %s: Load error = %v, want none", name, tc.timeout, err)
			}
		}
	}
	for _, tc := range []struct {
		timeout string
		wantErr bool
	}{{"5ns", true}, {"999us", true}, {"1ms", false}} {
		yaml := "checkers:\n  external:\n    enabled: true\n    allowedCidrs: [10.0.0.0/8]\n    timeout: " + tc.timeout + "\n"
		err := NewLoader(writeConfig(t, yaml)).Load()
		if tc.wantErr && (err == nil || !strings.Contains(err.Error(), "external.timeout")) {
			t.Errorf("external timeout %s: Load error = %v, want one naming external.timeout", tc.timeout, err)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("external timeout %s: Load error = %v, want none", tc.timeout, err)
		}
	}
}

// A password in an http target URL never reaches the validation error, which is logged on startup
// and on a failed reload.
func TestHTTPTargetErrorsMaskTheURLPassword(t *testing.T) {
	for _, raw := range []string{
		"ftp://svc:s3cret@host/health",
		"https://svc:s3cret@/health",
		"https://svc:s3cret@host/%zz",
		"https://svc:s3cret@host:port/health",
		"https://svc:s3%zzcret@host/health",
		"https://svc:s3c@ret@host:bad/health",
		"https://svc:s3cret@host/health\x7f",
		"svc:s3cret@host/health",            // no scheme: the credentials land in the opaque part
		"https:/svc:s3cret@host/health",     // one slash: they land in the path
		"https:svc:s3cret@host/health",      // no slash at all
		"https://svc:s3c#ret@host/health",   // an unescaped # ends the authority inside the password
		"https://svc:s3c?ret@host/health",   // so does ?
		"https://svc:s3c/ret@host:x/health", // and / (a base64 password)
		"https://svc:s3c ret@host/health",   // a space
	} {
		err := validateHTTP(HTTPCheckerConfig{Targets: []HTTPTarget{{URL: raw}}})
		if err == nil {
			t.Errorf("%q: validation passed, want an error", raw)
			continue
		}
		// Every password starts with s3; a bad escape inside one must not be quoted either.
		if strings.Contains(err.Error(), "s3") || (strings.Contains(raw, "s3%zz") && strings.Contains(err.Error(), "zz")) {
			t.Errorf("%q: the error carries the password: %v", raw, err)
		}
		if !strings.Contains(err.Error(), "checkers.http.targets[0].url") {
			t.Errorf("%q: the error does not name the target: %v", raw, err)
		}
	}
}

// The mask runs from the first colon to the last @, so a port followed by an @ in the path or query
// masks a URL that has no password: the error points at the masked part and does not invent one.
func TestHTTPTargetErrorPointsAtTheMaskedPart(t *testing.T) {
	for _, raw := range []string{
		"https://api.internal:8443/%zz/ops@corp.example",
		"https://api.internal:8443/v1/%zz?owner=ops@corp.example",
	} {
		err := validateHTTP(HTTPCheckerConfig{Targets: []HTTPTarget{{URL: raw}}})
		if err == nil {
			t.Errorf("%q: validation passed, want an error", raw)
			continue
		}
		if strings.Contains(err.Error(), "password") || !strings.Contains(err.Error(), "masked as xxxxx") {
			t.Errorf("%q: error = %v, want it to point at the masked part without naming a password", raw, err)
		}
	}
}

/* ── tcp: the connect deadline (3.0.0) ──────────────────────────────────── */

// 1s is the Linux initial SYN retransmission timeout, so under the 2.x default one lost SYN failed
// the probe; 3s leaves room for the first retransmit to be answered.
func TestDefaultTCPTimeoutOutlastsTheFirstSYNRetransmit(t *testing.T) {
	if got := DefaultConfig().Checkers.TCP.Timeout; got != 3*time.Second {
		t.Errorf("checkers.tcp.timeout default = %v, want 3s", got)
	}
}

// A probe of a dead peer holds its slot for the whole timeout; one still running at the next round
// delays it for every other peer, as the udp burst would.
func TestTCPTimeoutMustBeBelowTheInterval(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(*TCPCheckerConfig)
		wantErr bool
	}{
		{"defaults: 3s in 5s", func(*TCPCheckerConfig) {}, false},
		{"default timeout equal to the interval", func(c *TCPCheckerConfig) { c.Interval = 3 * time.Second }, true},
		{"timeout over the interval", func(c *TCPCheckerConfig) { c.Timeout = 6 * time.Second }, true},
		{"timeout just below the interval", func(c *TCPCheckerConfig) {
			c.Interval, c.Timeout = 3*time.Second, 2999*time.Millisecond
		}, false},
		{"disabled is not read", func(c *TCPCheckerConfig) { c.Enabled, c.Interval, c.Timeout = false, time.Second, time.Hour }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.modify(&cfg.Checkers.TCP)
			err := NewLoader("").validate(cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validate() error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				for _, key := range []string{"checkers.tcp.timeout", "checkers.tcp.interval"} {
					if !strings.Contains(err.Error(), key) {
						t.Errorf("refusal %q does not name %s", err, key)
					}
				}
			}
		})
	}
}

// A 2.x config with a short interval and no timeout ran on the old 1s default. On 3.0.0 it meets the
// 3s one, and the refusal has to say so, or the operator hunts for a timeout they never wrote.
func TestTCPShortIntervalWithoutATimeoutNamesTheNewDefault(t *testing.T) {
	err := NewLoader(writeConfig(t, "checkers:\n  tcp:\n    interval: 2s\n")).Load()
	if err == nil {
		t.Fatal("a 2s tcp interval under the 3s default timeout loaded")
	}
	if !strings.Contains(err.Error(), "checkers.tcp.timeout") || !strings.Contains(err.Error(), "3s") {
		t.Errorf("refusal %q must name checkers.tcp.timeout and its 3s default", err)
	}
}

/* ── icmp and pmtu: one probe inside its interval (3.0.0) ────────────────── */

// An echo still waiting at the next round holds its slot into that round, as a tcp probe would.
func TestICMPTimeoutMustBeBelowTheInterval(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(*ICMPCheckerConfig)
		wantErr bool
	}{
		{"defaults: 1s in 5s", func(*ICMPCheckerConfig) {}, false},
		{"timeout equal to the interval", func(c *ICMPCheckerConfig) { c.Timeout = 5 * time.Second }, true},
		{"timeout over the interval", func(c *ICMPCheckerConfig) { c.Timeout = 6 * time.Second }, true},
		{"timeout just below the interval", func(c *ICMPCheckerConfig) { c.Timeout = 4999 * time.Millisecond }, false},
		{"disabled is not read", func(c *ICMPCheckerConfig) { c.Enabled, c.Timeout = false, time.Hour }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.modify(&cfg.Checkers.ICMP)
			err := NewLoader("").validate(cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validate() error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				for _, key := range []string{"checkers.icmp.timeout", "checkers.icmp.interval"} {
					if !strings.Contains(err.Error(), key) {
						t.Errorf("refusal %q does not name %s", err, key)
					}
				}
			}
		})
	}
}

// The search tries the base and full-size datagrams twice each before it looks at its budget, so a
// silent peer costs 4 x timeout however short the interval: that must end before the next round.
func TestPMTUSearchMustEndInsideTheInterval(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(*PMTUCheckerConfig)
		wantErr bool
	}{
		{"defaults: 500ms in 60s", func(*PMTUCheckerConfig) {}, false},
		{"interval equal to 4 x timeout", func(c *PMTUCheckerConfig) { c.Interval = 2 * time.Second }, true},
		{"interval under 4 x timeout", func(c *PMTUCheckerConfig) { c.Interval = time.Second }, true},
		{"timeout as long as the interval", func(c *PMTUCheckerConfig) { c.Timeout = time.Minute }, true},
		{"interval just above 4 x timeout", func(c *PMTUCheckerConfig) { c.Interval = 2001 * time.Millisecond }, false},
		{"disabled is not read", func(c *PMTUCheckerConfig) { c.Enabled, c.Interval = false, time.Second }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.modify(&cfg.Checkers.PMTU)
			err := NewLoader("").validate(cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validate() error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				for _, key := range []string{"checkers.pmtu.interval", "checkers.pmtu.timeout"} {
					if !strings.Contains(err.Error(), key) {
						t.Errorf("refusal %q does not name %s", err, key)
					}
				}
			}
		})
	}
}

/* ── udp: one deadline per burst (3.0.0) ─────────────────────────────────── */

func TestDefaultUDPBurst(t *testing.T) {
	u := DefaultConfig().Checkers.UDP
	if u.ProbeTimeout != time.Second || u.PacketGap != 20*time.Millisecond || u.Packets != 5 {
		t.Errorf("udp defaults = probeTimeout %v, packetGap %v, packets %d; want 1s, 20ms, 5", u.ProbeTimeout, u.PacketGap, u.Packets)
	}
}

func TestLoadUDPBurstKeys(t *testing.T) {
	loader := NewLoader(writeConfig(t, "checkers:\n  udp:\n    interval: 3s\n    probeTimeout: 500ms\n    packetGap: 0s\n    packets: 10\n"))
	if err := loader.Load(); err != nil {
		t.Fatal(err)
	}
	u := loader.Get().Checkers.UDP
	if u.ProbeTimeout != 500*time.Millisecond || u.PacketGap != 0 || u.Packets != 10 || u.Interval != 3*time.Second {
		t.Errorf("udp = %+v, want probeTimeout 500ms, packetGap 0, packets 10, interval 3s", u)
	}
}

/*
The burst has to be over before the pair's next probe: packets x packetGap + probeTimeout is the
longest a probe of a silent peer runs, and a probe slot held past the interval starts the next round
late for every other peer. An enabled checker that does not fit is refused; a disabled one is not
read.
*/
func TestUDPBurstMustFitTheInterval(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(*UDPCheckerConfig)
		wantErr bool
	}{
		{"defaults: 5 x 20ms + 1s in 5s", func(*UDPCheckerConfig) {}, false},
		{"probeTimeout equal to the interval", func(u *UDPCheckerConfig) { u.Interval, u.ProbeTimeout = time.Second, time.Second }, true},
		{"burst exactly the interval", func(u *UDPCheckerConfig) {
			u.Packets, u.PacketGap = 100, 40*time.Millisecond // 4s + 1s = 5s
		}, true},
		{"burst just inside the interval", func(u *UDPCheckerConfig) { u.Packets, u.PacketGap = 100, 39*time.Millisecond }, false},
		{"absurd gap does not overflow", func(u *UDPCheckerConfig) { u.Packets, u.PacketGap = 100, time.Duration(1<<62) }, true},
		{"disabled is not read", func(u *UDPCheckerConfig) { u.Enabled, u.Interval, u.ProbeTimeout = false, time.Second, time.Hour }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.modify(&cfg.Checkers.UDP)
			err := NewLoader("").validate(cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validate() error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				for _, key := range []string{"checkers.udp.packets", "checkers.udp.packetGap", "checkers.udp.probeTimeout", "checkers.udp.interval"} {
					if !strings.Contains(err.Error(), key) {
						t.Errorf("refusal %q does not name %s", err, key)
					}
				}
			}
		})
	}
}

func TestUDPPacketGapZeroIsABackToBackBurst(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Checkers.UDP.PacketGap = 0
	if err := NewLoader("").validate(cfg); err != nil {
		t.Fatalf("packetGap 0 must be accepted: %v", err)
	}
}

/*
checkers.udp.timeout was the wait PER PACKET until 3.0.0; the burst's deadline is a different
quantity under a new key. A tuned value would otherwise be dropped in silence and the agent would
run on the 1s default, so anything but the old default refuses to start and names the new key. The
old default itself is what hand-written external-agent configs carry, so it loads with one warning
and changes nothing.
*/
func TestRemovedUDPTimeout(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		wantErr    bool
	}{
		{"tuned", "checkers:\n  udp:\n    timeout: 300ms\n", true},
		{"explicit zero", "checkers:\n  udp:\n    timeout: 0s\n", true},
		{"tuned on a disabled checker", "checkers:\n  udp:\n    enabled: false\n    timeout: 1s\n", true},
		{"old default", "checkers:\n  udp:\n    timeout: 250ms\n", false},
		{"old default spelled in seconds", "checkers:\n  udp:\n    timeout: 0.25s\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			loader := NewLoader(writeConfig(t, tc.yaml))
			err := loader.Load()
			if tc.wantErr {
				if err == nil {
					t.Fatal("a tuned checkers.udp.timeout loaded: it would be ignored without a word")
				}
				for _, want := range []string{"checkers.udp.timeout", "checkers.udp.probeTimeout"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("refusal %q does not name %s", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("the 2.5.2 default must keep loading: %v", err)
			}
			out := logs.String()
			if n := strings.Count(out, "level=WARN"); n != 1 || !strings.Contains(out, "checkers.udp.timeout") {
				t.Errorf("want exactly one warning naming checkers.udp.timeout, got %d:\n%s", n, out)
			}
			if got := loader.Get().Checkers.UDP.ProbeTimeout; got != time.Second {
				t.Errorf("probeTimeout = %v with the old timeout key set, want the 1s default untouched", got)
			}
		})
	}
}

// A config without the old key says nothing about it.
func TestNoUDPTimeoutNoWarning(t *testing.T) {
	logs := captureLog(t)
	if err := NewLoader(writeConfig(t, "checkers:\n  udp:\n    probeTimeout: 800ms\n")).Load(); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); strings.Contains(out, "level=WARN") {
		t.Errorf("a config without checkers.udp.timeout warned:\n%s", out)
	}
}

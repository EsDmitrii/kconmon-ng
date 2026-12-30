package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// --cycles reaches the controller, and the wait grows to fit the trace unless --timeout was given.
func TestMTRCommandCycles(t *testing.T) {
	body := `{"type":"mtr","success":true,"source":"node-1","destination":"node-2","details":{"target":"10.0.0.2","hops":[{"number":1,"ip":"10.0.0.2","rtt":500000,"lossRatio":0}]}}`
	for _, tc := range []struct {
		name    string
		args    []string
		cycles  int
		timeout string
	}{
		{"default", []string{"mtr", "node-1", "node-2"}, 0, "60"},
		{"more cycles stretch the wait", []string{"mtr", "node-1", "node-2", "--cycles", "100"}, 100, "105"},
		{"an explicit timeout is kept", []string{"mtr", "node-1", "node-2", "--cycles", "100", "--timeout", "30s"}, 100, "30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got struct {
				Cycles int `json:"cycles"`
			}
			var timeout string
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/v1/diagnostics", func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				_ = json.Unmarshal(raw, &got)
				timeout = r.URL.Query().Get("timeout")
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			})
			out, _, code := runCLI(t, mux, tc.args...)
			if code != exitOK {
				t.Fatalf("exit=%d\n%s", code, out)
			}
			mu.Lock()
			defer mu.Unlock()
			if got.Cycles != tc.cycles || timeout != tc.timeout {
				t.Errorf("cycles=%d timeout=%q, want %d and %q", got.Cycles, timeout, tc.cycles, tc.timeout)
			}
		})
	}
}

// Past the controller's cap of 100 the CLI refuses before asking, as the controller would.
func TestMTRCommandCyclesCap(t *testing.T) {
	var called bool
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/diagnostics", func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, n := range []string{"101", "-1"} {
		_, _, err := runRoot(t, fakeConnector{baseURL: srv.URL}, "mtr", "node-1", "node-2", "--cycles", n)
		if err == nil || !strings.Contains(err.Error(), "--cycles must be 1..100") {
			t.Errorf("--cycles %s: err = %v", n, err)
		}
	}
	if called {
		t.Error("a refused --cycles reached the controller")
	}
}

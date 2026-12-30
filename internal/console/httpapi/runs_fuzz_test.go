package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/EsDmitrii/kconmon-ng/internal/console/config"
)

// On-demand MTR traces use the same POST body as other runs. Stop at
// the runner boundary so no request can actually start a probe.
func FuzzRunAndTraceBody(f *testing.F) {
	f.Add([]byte(`{"sources":["a"],"destinations":["b"],"type":"tcp","plane":"pod","timeoutNs":30000000000}`))
	f.Add([]byte(`{"sources":["a"],"destinations":["b"],"type":"mtr","plane":"host","cycles":10,"timeoutNs":30000000000}`))
	f.Add([]byte(`{"type":"mtr","cycles":2}{}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > 65536 {
			t.Skip()
		}
		runner := newFakeRunner()
		s := Server{cfg: &config.Config{}, runner: runner}
		w := httptest.NewRecorder()
		s.handleRunsCreate(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/runs", bytes.NewReader(body)))
		if !json.Valid(w.Body.Bytes()) {
			t.Fatal("invalid JSON response")
		}
		if w.Code != http.StatusAccepted {
			if len(runner.started) != 0 || (w.Code != 400 && w.Code != 422 && w.Code != 503) {
				t.Fatalf("unexpected refusal: %d", w.Code)
			}
			return
		}
		var req runCreateRequest
		if len(runner.started) != 1 || json.Unmarshal(body, &req) != nil {
			t.Fatal("expected exactly one decoded request")
		}
		got := &runner.started[0]
		if !slices.Equal(req.Sources, got.Sources) || !slices.Equal(req.Destinations, got.Destinations) || req.Type != got.Type || req.Plane != got.Plane || req.Cycles != got.Cycles || req.TimeoutNs != int64(got.Timeout) || req.DurationNs != int64(got.Duration) || req.SampleIntervalNs != int64(got.RequestedSampleInterval) {
			t.Fatal("request changed before dispatch")
		}
	})
}

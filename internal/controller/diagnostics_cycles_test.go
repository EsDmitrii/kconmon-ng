package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// On-demand mtr runs 10 cycles unless the request asks for more (uplink card 4.3); the count reaches
// the agent, and a count the dispatch timeout cannot hold is refused before anything is dispatched.
func TestDiagnosticsMTRCycles(t *testing.T) {
	details, _ := json.Marshal(model.CheckResult{Type: model.CheckMTR, Success: true})
	for _, tc := range []struct {
		name   string
		body   string
		query  string
		code   int
		cycles uint32
	}{
		{"default", `{"source":"node-a","destination":"node-b","type":"mtr"}`, "", http.StatusOK, 0},
		{"fits the default timeout", `{"source":"node-a","destination":"node-b","type":"mtr","cycles":50}`, "", http.StatusOK, 50},
		{"needs a longer timeout", `{"source":"node-a","destination":"node-b","type":"mtr","cycles":100}`, "", http.StatusBadRequest, 0},
		{"with the longer timeout", `{"source":"node-a","destination":"node-b","type":"mtr","cycles":100}`, "?timeout=120", http.StatusOK, 100},
		{"the cap fits the longest timeout", `{"source":"node-a","destination":"node-b","type":"mtr","cycles":100}`, "?timeout=103", http.StatusOK, 100},
		{"past the cap", `{"source":"node-a","destination":"node-b","type":"mtr","cycles":101}`, "?timeout=120", http.StatusBadRequest, 0},
		{"negative", `{"source":"node-a","destination":"node-b","type":"mtr","cycles":-1}`, "", http.StatusBadRequest, 0},
		{"not mtr", `{"source":"node-a","destination":"node-b","type":"icmp","cycles":20}`, "", http.StatusBadRequest, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disp := &fakeDispatcher{result: &pb.TaskResult{Success: true, DetailsJson: details}}
			h := newDiagTestHandler(t, disp, false, false)
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/diagnostics"+tc.query, strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.code {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.code, w.Body)
			}
			if tc.code != http.StatusOK {
				if disp.gotReq != nil {
					t.Error("a refused request was dispatched")
				}
				return
			}
			if got := disp.gotReq.GetMtrCycles(); got != tc.cycles {
				t.Errorf("mtr_cycles = %d, want %d", got, tc.cycles)
			}
		})
	}
}

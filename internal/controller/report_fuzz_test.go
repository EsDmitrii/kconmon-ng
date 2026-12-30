package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func FuzzTraceReportJSON(f *testing.F) {
	f.Add([]byte(`{"id":"abc","sourceNode":"n1","hops":[{"number":1}]}`))
	f.Add([]byte(`{"id":"a/b","sourceNode":"n1"}`))
	f.Add([]byte(`{"id":"abc","sourceNode":"n1"}{}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > traceReportMaxBytes+1 {
			t.Skip()
		}
		var rep model.TraceReport
		valid := len(raw) <= traceReportMaxBytes && json.Unmarshal(raw, &rep) == nil && rep.SourceNode != "" && len(rep.ID) > 0 && len(rep.ID) <= 64 && !strings.ContainsAny(rep.ID, "/?#% \t\n") && len(rep.Hops) <= 64
		if valid && rep.SourceNode != "n1" {
			t.Skip()
		}
		ts := newTraceServer(t, nil)
		_, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), &pb.TraceReportRequest{AgentId: "n1/agent-1", ReportJson: raw})
		if valid {
			stored, ok := ts.srv.TraceStore().Get(rep.ID)
			if err != nil || !ok || stored.SourceNode != "n1" || len(stored.Hops) != len(rep.Hops) {
				t.Fatalf("report lost: %v", err)
			}
		} else if status.Code(err) != codes.InvalidArgument || ts.srv.TraceStore().Len() != 0 {
			t.Fatalf("invalid report: %v", err)
		}
	})
}

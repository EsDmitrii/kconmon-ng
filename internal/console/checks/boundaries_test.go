package checks_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/console/checks"
)

func TestCycleBudgetDiagnostic(t *testing.T) {
	err := checks.ValidateCycles("mtr", 7, 9*time.Second)
	if err == nil || !strings.Contains(err.Error(), "7 cycles take about 10s, more than the 9s timeout per pair") {
		t.Fatalf("cycle budget: %v", err)
	}
}

func TestEpisodeWithoutHopsKeepsTypedDestination(t *testing.T) {
	for _, kind := range []string{"peer", "anchor"} {
		rep := reverseReport()
		rep.Destination.Kind = kind
		rep.Hops = nil
		st := &episodeStore{}
		if _, err := checks.RecordEpisodeTrace(t.Context(), st, rep); err != nil {
			t.Fatal(err)
		}
		row := st.runs[rep.ID]
		var spec checks.EpisodeSpec
		if err := json.Unmarshal(row.Spec, &spec); err != nil {
			t.Fatal(err)
		}
		want := checks.NodeDestination(rep.Destination.Name)
		if kind == "anchor" {
			want = checks.Destination{Kind: kind, Name: rep.Destination.Name, Address: rep.Destination.Address}
		}
		if row.ProjectPath || len(spec.TypedDestinations) != 1 || spec.TypedDestinations[0] != want {
			t.Fatalf("project=%v destinations=%+v", row.ProjectPath, spec.TypedDestinations)
		}
	}
}

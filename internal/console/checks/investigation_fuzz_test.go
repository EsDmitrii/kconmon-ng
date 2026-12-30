package checks_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"unicode/utf8"

	"github.com/EsDmitrii/kconmon-ng/internal/console/checks"
)

// Pass real episode specs through the UI's investigation filter. Go-only
// checkouts can run the rest of the package without installing web dependencies.
func FuzzInvestigationSources(f *testing.F) {
	const web = "../../../web"
	if _, err := os.Stat(web + "/node_modules/vite"); os.IsNotExist(err) {
		f.Skip("requires web dependencies")
	}
	if _, err := exec.LookPath("node"); err != nil {
		f.Skip("requires node")
	}
	// Close stdin before cancelling the child so Vite can shut down cleanly.
	ctx, cancel := context.WithCancel(context.WithoutCancel(f.Context()))
	f.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "node", "src/lib/testdata/investigation-fuzz.mjs")
	cmd.Dir = web
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		f.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		f.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() {
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			f.Error(err)
		}
	})
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	f.Add("n1", "n2", "peer", "n2")
	f.Add("n1", "n2", "anchor", "n2")
	f.Add("n→1", "n2", "gateway", "gateway")
	f.Fuzz(func(t *testing.T, src, dst, kind, name string) {
		if src == "" || dst == "" || len(src)+len(dst)+len(kind)+len(name) > 2048 || !utf8.ValidString(src) || !utf8.ValidString(dst) || !utf8.ValidString(kind) || !utf8.ValidString(name) {
			t.Skip()
		}
		rep := reverseReport()
		rep.SourceNode, rep.Destination.Name, rep.Destination.Kind = src, dst, kind
		st := &episodeStore{}
		if _, err := checks.RecordEpisodeTrace(t.Context(), st, rep); err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(map[string]any{"spec": st.runs[rep.ID].Spec, "name": name}); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Source, Destination string
			Matches, Legacy     bool
		}
		if err := dec.Decode(&got); err != nil {
			t.Fatal(err)
		}
		if kind == "gateway" {
			dst = "gateway"
		}
		if got.Source != src || got.Destination != dst || got.Matches != (src == name || kind == "peer" && dst == name) || got.Legacy != (name == src || name == dst) {
			t.Fatalf("unexpected scope: %+v", got)
		}
	})
}

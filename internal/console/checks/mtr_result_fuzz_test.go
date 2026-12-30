package checks

import (
	"slices"
	"testing"
	"time"
)

// Trace history must identify the same path on read as on insertion,
// including all-silent paths and old payloads with no type.
func FuzzMTRResult(f *testing.F) {
	f.Add([]byte(`{"type":"mtr","details":{"hops":[{"number":1,"ip":" "},{"number":2,"ip":"192.0.2.1"}]}}`))
	f.Add([]byte(`{"details":{"hops":[{"number":1}]}}`))
	f.Add([]byte(`{"type":"tcp","details":{"hops":[{}]}}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 65536 {
			t.Skip()
		}
		hops, hash, ok := TraceFromResult(raw)
		snapshot, project := ProjectMTRSnapshot(&Spec{Type: "mtr"}, &Pair{Source: "n1", Destination: NodeDestination("n2")}, raw, time.Unix(1, 0), "run")
		if ok != project || ok && (len(hops) == 0 || hash == "" || hash != snapshot.PathHash || !slices.Equal(hops, snapshot.Hops)) {
			t.Fatal("inconsistent path projection")
		}
		for _, hop := range hops {
			if hop.IP == "" {
				t.Fatal("empty silent hop")
			}
		}
	})
}

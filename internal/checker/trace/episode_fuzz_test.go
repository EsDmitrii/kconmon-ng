package trace

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// The agent and console must render the same mtr report across a JSON relay.
func FuzzEpisodeReport(f *testing.F) {
	f.Add([]byte(`{"sourceNode":"n1","mode":"icmp","trigger":{"kind":"peer","target":"n2"},"hops":[{"number":1,"sent":3,"lossRatio":1}]}`))
	f.Add([]byte(`{"sourceNode":"n2","mode":"udp","cycles":2,"hops":[{"address":"2001:db8:1234:5678:1234:5678:9abc:def0","others":["192.0.2.1"],"sent":2,"received":2}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var rep model.TraceReport
		if len(data) > 65536 || json.Unmarshal(data, &rep) != nil || len(rep.Hops) > MaxHops {
			t.Skip()
		}
		encoded, err := json.Marshal(&rep)
		if err != nil {
			t.Skip()
		} // Times outside the JSON encoder's range cannot originate on the agent.
		var restored model.TraceReport
		if err = json.Unmarshal(encoded, &restored); err != nil {
			t.Fatal(err)
		}
		again, err := json.Marshal(&restored)
		if err != nil || !bytes.Equal(encoded, again) {
			t.Fatalf("unstable JSON: %v", err)
		}
		text := Text(&rep)
		if text != Text(&restored) || !strings.Contains(text, "\nHOST: "+rep.SourceNode) || !strings.HasSuffix(text, "\n") {
			t.Fatal("mtr report did not survive JSON relay")
		}
	})
}

package trace

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// The production path only writes mtr text. Read its columns independently,
// including the missing percent sign when 100.0 fills the entire field.
func FuzzMTRText(f *testing.F) {
	f.Add(uint8(27), uint8(25), uint16(60), uint16(59), uint32(10000))
	f.Add(uint8(28), uint8(26), uint16(10), uint16(0), uint32(0))
	f.Fuzz(func(t *testing.T, hostLen, addrLen uint8, sent, received uint16, us uint32) {
		n := int(sent)%1000 + 1
		got := int(received) % (n + 1)
		host := strings.Repeat("h", int(hostLen)%64+1)
		ip := strings.Repeat("a", int(addrLen)%40)
		last := time.Duration(us%999000) * time.Microsecond
		lines := mtrReport(host, []model.TraceHop{{Number: 1, Address: ip, Sent: n, Received: got, Last: last}})
		if ip == "" {
			ip = "???"
		}
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "HOST: "+host) {
			t.Fatalf("header %q", lines)
		}
		fields := strings.Fields(lines[1])
		if len(fields) != 9 || fields[0] != "1.|--" || fields[1] != ip || fields[3] != strconv.Itoa(n) {
			t.Fatalf("columns %q", lines[1])
		}
		loss, err := strconv.ParseFloat(strings.TrimSuffix(fields[2], "%"), 64)
		if err != nil || math.Abs(loss-100*float64(n-got)/float64(n)) > 0.051001 {
			t.Fatalf("loss %d/%d: %q", got, n, fields)
		}
		ms, err := strconv.ParseFloat(fields[4], 64)
		if err != nil || math.Abs(ms-float64(last)/float64(time.Millisecond)) > 0.050001 {
			t.Fatalf("last %s: %q", last, fields)
		}
	})
}

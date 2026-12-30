package trace

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// Text renders a report as three header lines over mtr's report (`mtr -r`) byte for byte: the
// Start line, the HOST line and one line per hop, with mtr's default fields and column quirks.
// Addresses only: names are the console's enrichment, not the agent's.
func Text(rep *model.TraceReport) string {
	var b strings.Builder
	b.WriteString(headerLine(rep))
	b.WriteByte('\n')
	b.WriteString("Trigger: " + triggerText(&rep.Trigger))
	b.WriteByte('\n')
	// mtr prints the local time with %z; a report is UTC.
	b.WriteString("Start: " + rep.Start.UTC().Format("2006-01-02T15:04:05-0700"))
	b.WriteByte('\n')
	for _, line := range mtrReport(rep.SourceNode, rep.Hops) {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func headerLine(rep *model.TraceReport) string {
	name := "kconmon-ng trace"
	if rep.AgentVersion != "" {
		name = "kconmon-ng " + rep.AgentVersion + " trace"
	}
	mode := "ICMP echo"
	if rep.Mode == model.TraceModeUDP {
		mode = "UDP datagrams"
	}
	network := rep.NetworkMode + " network"
	if rep.HopsPastNodeSilent {
		network += ", hops past the node silent"
	}
	return fmt.Sprintf("%s: %s, %d bytes, %d cycles at %s, %s",
		name, mode, rep.Size, rep.Cycles, seconds(rep.Interval), network)
}

func triggerText(t *model.TraceTrigger) string {
	at := t.At.UTC().Format(time.RFC3339)
	switch t.Kind {
	case "":
		return "none"
	case "on-demand":
		return "on demand at " + at
	}
	what := t.Kind
	if t.Target != "" {
		what += " " + t.Target
	}
	if t.Detail != "" {
		return what + " " + t.Detail + " at " + at
	}
	return fmt.Sprintf("%s loss %.1f%% over %s at %s", what, t.LossRatio*100, seconds(t.Window), at)
}

// seconds writes a duration the way the card's header does: 1s, 60s, 0.5s.
func seconds(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.FormatInt(int64(d/time.Second), 10) + "s"
	}
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + "s"
}

// mtr's report geometry (report.c): the host column is 33 wide and the fields are written at a
// fixed offset into the line, each one over whatever the previous one left. A 100.0% loss is
// seven characters in a six-wide field, so Snt overwrites its '%' and mtr prints "100.0": so do we.
const reportHostWidth = 33

type reportField struct {
	title string
	width int
	value func(h *model.TraceHop) string
}

func ms(d time.Duration) float64 { return float64(d/time.Microsecond) / 1000.0 }

// reportFields are mtr's defaults, "LS NABWV".
var reportFields = []reportField{
	{"Loss%", 6, func(h *model.TraceHop) string {
		return fmt.Sprintf(" %4.1f%%", float64(lossMilliPercent(h.Sent, h.Received))/1000.0)
	}},
	{"Snt", 6, func(h *model.TraceHop) string { return fmt.Sprintf(" %5d", h.Sent) }},
	{" ", 1, func(*model.TraceHop) string { return " " }},
	{"Last", 6, func(h *model.TraceHop) string { return fmt.Sprintf(" %5.1f", ms(h.Last)) }},
	{"Avg", 6, func(h *model.TraceHop) string { return fmt.Sprintf(" %5.1f", ms(h.Avg)) }},
	{"Best", 6, func(h *model.TraceHop) string { return fmt.Sprintf(" %5.1f", ms(h.Best)) }},
	{"Wrst", 6, func(h *model.TraceHop) string { return fmt.Sprintf(" %5.1f", ms(h.Worst)) }},
	{"StDev", 6, func(h *model.TraceHop) string { return fmt.Sprintf(" %5.1f", ms(h.StDev)) }},
}

func hopName(h *model.TraceHop) string {
	if h.Address == "" {
		return "???"
	}
	return h.Address
}

// mtrReport is `mtr -r`, or `mtr -r -w` when a name would not fit its column: plain mtr cuts the
// HOST name at 27 characters and a hop's address at 25, which loses most of an IPv6 address.
func mtrReport(host string, hops []model.TraceHop) []string {
	width := reportHostWidth
	wide := len(host) > reportHostWidth-len("HOST: ")
	for i := range hops {
		if len(hopName(&hops[i])) > reportHostWidth-len(" 99.|-- ") {
			wide = true
		}
	}
	if wide {
		width = len(host)
		for i := range hops {
			width = max(width, len(hopName(&hops[i])))
		}
	}
	// at is where the fields start: the fixed column, or in wide mode the end of the padded name.
	at := func(line string) int {
		if wide {
			return len(line)
		}
		return width
	}

	lines := make([]string, 0, len(hops)+1)
	line := fmt.Sprintf("HOST: %-*s", width, host)
	off := at(line)
	for _, f := range reportFields {
		line = line[:off] + fmt.Sprintf("%*s", f.width, f.title)
		off += f.width
	}
	lines = append(lines, line)

	for i := range hops {
		h := &hops[i]
		line = fmt.Sprintf(" %2d.|-- %-*s", h.Number, width, hopName(h))
		off = at(line)
		for _, f := range reportFields {
			line = line[:min(off, len(line))] + f.value(h)
			off += f.width
		}
		lines = append(lines, line)
		for _, other := range h.Others {
			lines = append(lines, fmt.Sprintf("        %-*s", width, other))
		}
	}
	return lines
}

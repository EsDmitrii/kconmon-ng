package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// episodeNamespace turns a report id that is not a UUID (the controller accepts any short token) into
// a stable run id: the same report always lands on the same row.
var episodeNamespace = uuid.MustParse("6f1b6a54-3c1e-4f43-9f55-0b6c1f6e2d71")

// EpisodeStore is what recording an episode trace needs from the database.
type EpisodeStore interface {
	InsertEpisodeRun(ctx context.Context, in *store.EpisodeRunInput) (store.RunResult, bool, error)
	ProjectEpisodePath(ctx context.Context, in *store.PathSnapshotInput) error
}

// EpisodeRunID is the run id an episode report is stored under.
func EpisodeRunID(reportID string) string {
	if id, err := uuid.Parse(reportID); err == nil {
		return id.String()
	}
	return uuid.NewSHA1(episodeNamespace, []byte(reportID)).String()
}

// EpisodeDestination is the label a report's destination carries in run and path history: a peer's
// node name, an anchor's name, or "gateway".
func EpisodeDestination(rep *model.TraceReport) string {
	switch {
	case rep.Destination.Kind == "gateway":
		return "gateway"
	case rep.Destination.Name != "":
		return rep.Destination.Name
	default:
		return rep.Destination.Address
	}
}

// EpisodeSpec is the spec column of an episode run. The checks.Spec fields keep the run readable by
// every page that reads runs; Episode carries what only a report knows.
type EpisodeSpec struct {
	Sources           []string
	Destinations      []string
	TypedDestinations []Destination `json:",omitempty"`
	Type              string
	Plane             string
	Episode           EpisodeInfo
}

// EpisodeInfo is the report's identity and cause, without its hops.
type EpisodeInfo struct {
	ReportID    string                 `json:"reportId"`
	Destination model.TraceDestination `json:"destination"`
	Trigger     model.TraceTrigger     `json:"trigger"`
	NetworkMode string                 `json:"networkMode"`
	Mode        string                 `json:"mode"`
	Size        int                    `json:"size"`
	Cycles      int                    `json:"cycles"`
}

// episodeResult is the result column of an episode run: an mtr result the projector and every MTR
// reader understand, plus the report itself, from which the text is rendered.
type episodeResult struct {
	Type      model.CheckType    `json:"type"`
	Success   bool               `json:"success"`
	Source    string             `json:"source"`
	Duration  time.Duration      `json:"duration"`
	Error     string             `json:"error,omitempty"`
	Timestamp time.Time          `json:"timestamp"`
	Details   model.MTRDetails   `json:"details"`
	Report    *model.TraceReport `json:"report"`
}

// EpisodeReportFrom reads the report back out of a stored result; ok is false for any result that is
// not an episode trace's.
func EpisodeReportFrom(resultJSON json.RawMessage) (*model.TraceReport, bool) {
	if len(resultJSON) == 0 {
		return nil, false
	}
	var res struct {
		Report *model.TraceReport `json:"report"`
	}
	if err := json.Unmarshal(resultJSON, &res); err != nil || res.Report == nil || res.Report.ID == "" {
		return nil, false
	}
	return res.Report, true
}

// EpisodeText is the report as an operator hands it to a provider: `mtr -r` under its header.
func EpisodeText(rep *model.TraceReport) string { return trace.Text(rep) }

// RecordEpisodeTrace stores one agent's episode trace as an `episode` run (uplink card 4.4 point 3)
// and projects it into path history the way a dispatched mtr result is. It reports whether the
// report was new: a replay can finish a pending projection without counting it twice.
func RecordEpisodeTrace(ctx context.Context, st EpisodeStore, rep *model.TraceReport) (bool, error) {
	if rep == nil || rep.ID == "" || rep.SourceNode == "" {
		return false, errors.New("episode trace without an id or a source node")
	}
	if rep.Start.IsZero() {
		return false, fmt.Errorf("episode trace %s without a start time", rep.ID)
	}
	end := rep.End
	if end.Before(rep.Start) {
		end = rep.Start
	}
	dest := EpisodeDestination(rep)
	spec := EpisodeSpec{
		Sources:      []string{rep.SourceNode},
		Destinations: []string{dest},
		Type:         string(model.CheckMTR),
		Plane:        "pod",
		Episode: EpisodeInfo{
			ReportID: rep.ID, Destination: rep.Destination, Trigger: rep.Trigger,
			NetworkMode: rep.NetworkMode, Mode: rep.Mode, Size: rep.Size, Cycles: rep.Cycles,
		},
	}
	if rep.Destination.Kind == "peer" {
		spec.TypedDestinations = []Destination{NodeDestination(dest)}
	} else {
		spec.TypedDestinations = []Destination{{Kind: rep.Destination.Kind, Name: dest, Address: rep.Destination.Address}}
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return false, fmt.Errorf("encode episode spec: %w", err)
	}

	res := episodeResult{
		Type: model.CheckMTR, Success: rep.Reached, Source: rep.SourceNode,
		Duration: end.Sub(rep.Start), Timestamp: rep.Start.UTC(), Details: episodeDetails(rep), Report: rep,
	}
	if !rep.Reached {
		res.Error = fmt.Sprintf("MTR: %s did not answer", rep.Destination.Address)
	}
	resultJSON, err := json.Marshal(res)
	if err != nil {
		return false, fmt.Errorf("encode episode result: %w", err)
	}

	row, inserted, err := st.InsertEpisodeRun(ctx, &store.EpisodeRunInput{
		ID: EpisodeRunID(rep.ID), SourceNode: rep.SourceNode, DestinationNode: dest,
		Start: rep.Start.UTC(), End: end.UTC(), Success: rep.Reached, Error: res.Error,
		Spec: specJSON, Result: resultJSON, ProjectPath: len(rep.Hops) > 0,
	})
	if err != nil || row.RunID == "" {
		return inserted, err
	}
	hops, hash, ok := TraceFromResult(row.Result)
	if !ok {
		return inserted, nil
	}
	err = st.ProjectEpisodePath(ctx, &store.PathSnapshotInput{
		SourceNode: row.SourceNode, Destination: row.DestinationNode, PathHash: hash, Hops: hops, SeenAt: row.RecordedAt.UTC(), RunID: row.RunID,
	})
	if err != nil {
		return inserted, fmt.Errorf("project episode trace %s into path history: %w", rep.ID, err)
	}
	return inserted, nil
}

func episodeDetails(rep *model.TraceReport) model.MTRDetails {
	hops := make([]model.MTRHop, 0, len(rep.Hops))
	for i := range rep.Hops {
		h := &rep.Hops[i]
		hops = append(hops, model.MTRHop{
			Number: h.Number, IP: h.Address, RTT: h.Avg, LossRatio: h.LossRatio,
			Sent: h.Sent, Received: h.Received, Last: h.Last, Best: h.Best, Worst: h.Worst, StDev: h.StDev,
			Others: h.Others,
		})
	}
	return model.MTRDetails{
		Target: rep.Destination.Address, Hops: hops, Reached: rep.Reached,
		Mode: rep.Mode, Cycles: rep.Cycles, Size: rep.Size,
	}
}

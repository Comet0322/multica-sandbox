package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Files the run leaves beside the driver's: the dispatch record read from
// Postgres after the run, the simulated pods' events, and load.sh's events
// (the leader killed, the new leader leading, the replica back).
const (
	fileRecord    = "record-tasks.json"
	fileSimEvents = "simpods-events.jsonl"
	fileEvents    = "events.jsonl"
)

// History is everything the run recorded, times as offsets in seconds from
// its start. The checker and the report read only this.
type History struct {
	P        *Profile
	Run      RunInfo
	WS       []Workspace
	Arrivals []ArrivalLog
	Samples  []Sample
	Tasks    []*TaskRec
	Issues   map[string]IssueLog
	Events   []Event
	// Sim holds the simulated pods' events; nil on real pods.
	Sim []SimEvent
	// RecordOnly are the tasks of the dispatch record Multica did not
	// report.
	RecordOnly []string
}

// TaskRec is one task: Multica's view of it joined with the dispatch
// record's and, on simulated pods, how often a pod started it. A time not
// known is NaN.
type TaskRec struct {
	ID, Issue, WS, Status, Priority, Error string
	Attempt                                int
	Created, Started, Ended                float64

	InRecord                            bool
	Claimed, Handed, RecEnded           float64
	Pod, Key, RecState, EndReason, Fail string
	// Execs counts the simulated pods' start events; -1 on real pods.
	Execs int
}

// WaitClaim is the queued-to-claimed wait; NaN when never claimed.
func (t *TaskRec) WaitClaim() float64 { return t.Claimed - t.Created }

// WaitStart is the queued-to-started wait as Multica saw it.
func (t *TaskRec) WaitStart() float64 { return t.Started - t.Created }

// Event is one of load.sh's events.
type Event struct {
	T       float64 `json:"t"`
	Ev      string  `json:"ev"`
	Replica string  `json:"replica,omitempty"`
	GapS    float64 `json:"gap_s,omitempty"`
}

// SimEvent is one of simpods' events.
type SimEvent struct {
	T    float64 `json:"t"`
	Ev   string  `json:"ev"`
	Pod  string  `json:"pod"`
	Task string  `json:"task"`
	Live int     `json:"live"`
}

type recordRow struct {
	ID         string  `json:"id"`
	Tenant     string  `json:"tenant"`
	Key        string  `json:"key"`
	Pod        *string `json:"pod"`
	State      string  `json:"state"`
	ClaimedAt  string  `json:"claimed_at"`
	StartedAt  *string `json:"started_at"`
	EndedAt    *string `json:"ended_at"`
	EndReason  string  `json:"end_reason"`
	FailReason string  `json:"fail_reason"`
}

// LoadHistory reads a run's state directory.
func LoadHistory(p *Profile, dir string) (*History, error) {
	h := &History{P: p, WS: p.Expanded(), Issues: map[string]IssueLog{}}
	if err := readJSON(filepath.Join(dir, fileRun), &h.Run); err != nil {
		return nil, fmt.Errorf("the driver's run.json: %w", err)
	}
	t0 := h.Run.T0
	off := func(abs float64) float64 { return abs - t0 }
	ts := func(s *string) float64 {
		if s == nil || *s == "" {
			return math.NaN()
		}
		t, err := time.Parse(time.RFC3339Nano, *s)
		if err != nil {
			return math.NaN()
		}
		return off(unix(t))
	}
	if err := readLines(filepath.Join(dir, fileArrivals), func(a *ArrivalLog) { h.Arrivals = append(h.Arrivals, *a) }); err != nil {
		return nil, err
	}
	if err := readLines(filepath.Join(dir, fileSamples), func(s *Sample) { s.T = off(s.T); h.Samples = append(h.Samples, *s) }); err != nil {
		return nil, err
	}
	if err := readLines(filepath.Join(dir, fileIssues), func(i *IssueLog) { h.Issues[i.ID] = *i }); err != nil {
		return nil, err
	}
	byID := map[string]*TaskRec{}
	err := readLines(filepath.Join(dir, fileTasks), func(m *MulticaTask) {
		t := &TaskRec{ID: m.ID, Issue: m.Issue, WS: m.WS, Status: m.Status, Attempt: m.Attempt,
			Priority: h.Issues[m.Issue].Priority, Created: ts(&m.CreatedAt), Started: ts(m.StartedAt), Ended: ts(m.CompletedAt),
			Claimed: math.NaN(), Handed: math.NaN(), RecEnded: math.NaN(), Execs: -1}
		if m.Error != nil {
			t.Error = *m.Error
		}
		h.Tasks = append(h.Tasks, t)
		byID[t.ID] = t
	})
	if err != nil {
		return nil, err
	}
	var rows []recordRow
	if err := readJSON(filepath.Join(dir, fileRecord), &rows); err != nil {
		return nil, fmt.Errorf("the dispatch record: %w", err)
	}
	for _, r := range rows {
		t := byID[r.ID]
		if t == nil {
			h.RecordOnly = append(h.RecordOnly, r.ID)
			continue
		}
		claimed := r.ClaimedAt
		t.InRecord, t.Claimed, t.Handed, t.RecEnded = true, ts(&claimed), ts(r.StartedAt), ts(r.EndedAt)
		t.Key, t.RecState, t.EndReason, t.Fail = r.Key, r.State, r.EndReason, r.FailReason
		if r.Pod != nil {
			t.Pod = *r.Pod
		}
	}
	if err := readLines(filepath.Join(dir, fileEvents), func(e *Event) { e.T = off(e.T); h.Events = append(h.Events, *e) }); err != nil {
		return nil, err
	}
	if h.P.Mode == "simulated" {
		h.Sim = []SimEvent{}
		for _, t := range h.Tasks {
			t.Execs = 0
		}
		err := readLines(filepath.Join(dir, fileSimEvents), func(e *SimEvent) {
			e.T = off(e.T)
			h.Sim = append(h.Sim, *e)
			if t := byID[e.Task]; t != nil && e.Ev == "start" {
				t.Execs++
			}
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(h.Tasks, func(i, j int) bool { return h.Tasks[i].Created < h.Tasks[j].Created })
	return h, nil
}

// readLines decodes a JSON-lines file; a file that does not exist is empty.
func readLines[T any](path string, each func(*T)) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for n := 1; sc.Scan(); n++ {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return fmt.Errorf("%s:%d: %w", path, n, err)
		}
		each(&v)
	}
	return sc.Err()
}

// workspace returns the run's workspace by name.
func (h *History) workspace(name string) (Workspace, bool) {
	for _, w := range h.WS {
		if w.Name == name {
			return w, true
		}
	}
	return Workspace{}, false
}

// sampleAt is the last good sample at or before t; nil before the first.
func (h *History) sampleAt(t float64) *Sample {
	i := sort.Search(len(h.Samples), func(i int) bool { return h.Samples[i].T > t })
	for i--; i >= 0; i-- {
		if h.Samples[i].OK {
			return &h.Samples[i]
		}
	}
	return nil
}

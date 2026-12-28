// Package viewer turns a Trialset export into a private, offline HTML report.
package viewer

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strconv"

	ts "github.com/shanthropic/trialset"
)

const maxExportBytes = 256 << 20

type report struct {
	Plan      ts.Manifest    `json:"plan"`
	Evidence  []ts.Evidence  `json:"evidence"`
	Grades    []ts.Grade     `json:"grades"`
	Attempts  []ts.Attempt   `json:"attempts"`
	Metadata  jsontext.Value `json:"metadata,omitempty"`
	Summary   jsontext.Value `json:"summary,omitempty"`
	Metrics   []metric       `json:"metrics"`
	selection *ts.Selection
}

type metric struct {
	ts.Summary
	Revision    string `json:"revision"`
	KeyRevision string `json:"key_revision"`
	Applicable  int    `json:"applicable,omitzero"`
}

func load(root *os.Root) (*report, error) {
	var r report
	remaining := int64(maxExportBytes)
	for _, name := range []string{"plan.json", "evidence.jsonl", "grades.jsonl", "metadata.json", "attempts.jsonl", "summary.json"} {
		info, err := root.Lstat(name)
		optional := name == "metadata.json" || name == "attempts.jsonl" || name == "summary.json"
		if optional && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() > remaining {
			return nil, fmt.Errorf("%s: expected a regular file within the 256 MiB export limit", name)
		}
		f, err := root.Open(name)
		if err != nil {
			return nil, err
		}
		lr := &io.LimitedReader{R: f, N: remaining + 1}
		err = r.read(name, lr)
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		remaining = lr.N - 1
		if remaining < 0 {
			return nil, errors.New("export exceeds 256 MiB")
		}
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	// Job records are already present in evidence, in manifest order.
	r.Plan.Jobs = nil
	return &r, nil
}

func (r *report) read(name string, src io.Reader) error {
	switch name {
	case "plan.json":
		var err error
		r.Plan, err = ts.LoadManifest(src)
		return err
	case "evidence.jsonl":
		return readRows(src, &r.Evidence, func(e *ts.Evidence) bool {
			return e.Schema == ts.Schema && len(r.Evidence) < len(r.Plan.Jobs) && e.Job == r.Plan.Jobs[len(r.Evidence)]
		})
	case "grades.jsonl":
		return readRows(src, &r.Grades, func(g *ts.Grade) bool { return g.Validate() == nil })
	case "attempts.jsonl":
		r.Attempts = []ts.Attempt{} // Distinguish an empty log from an absent one.
		return readRows(src, &r.Attempts, func(a *ts.Attempt) bool {
			return a.Schema == ts.Schema && a.JobID != "" && a.Attempt > 0
		})
	case "summary.json":
		if err := json.UnmarshalRead(src, &r.Summary); err != nil || r.Summary.Kind() != '[' {
			return errors.New("expected a summary array")
		}
	case "metadata.json":
		if err := json.UnmarshalRead(src, &r.Metadata); err != nil || r.Metadata.Kind() != '{' {
			return errors.New("expected a metadata object")
		}
		var header struct {
			ManifestID string         `json:"manifest_id"`
			Selection  jsontext.Value `json:"selection"`
		}
		if json.Unmarshal(r.Metadata, &header) != nil || (header.ManifestID != "" && header.ManifestID != r.Plan.ID) {
			return errors.New("invalid manifest reference")
		}
		if header.Selection != nil {
			if json.Unmarshal(header.Selection, &r.selection, json.RejectUnknownMembers(true)) != nil || r.selection == nil {
				return errors.New("invalid selection")
			}
		}
	}
	return nil
}

func readRows[T any](src io.Reader, rows *[]T, valid func(*T) bool) error {
	s := bufio.NewScanner(src)
	s.Buffer(nil, maxExportBytes+1)
	for s.Scan() {
		var row T
		if json.Unmarshal(s.Bytes(), &row, json.RejectUnknownMembers(true)) != nil || !valid(&row) {
			return fmt.Errorf("line %d: invalid JSON record", len(*rows)+1)
		}
		*rows = append(*rows, row)
	}
	return s.Err()
}

func (r *report) validate() error {
	if len(r.Evidence) != len(r.Plan.Jobs) {
		return errors.New("evidence.jsonl: expected one record per planned job")
	}
	for i, e := range r.Evidence {
		if e.Attempt < 0 || e.Attempt > max(1, e.Job.TurnLimit)*ts.MaxAttempts || (e.Cost != nil && *e.Cost < 0) {
			return fmt.Errorf("evidence.jsonl line %d: invalid job record", i+1)
		}
		if e.Outcome != nil {
			switch e.Outcome.Kind {
			case ts.Accepted, ts.Continued, ts.NotSent, ts.Limited, ts.Rejected, ts.Unknown, ts.Quarantined:
			default:
				return fmt.Errorf("evidence.jsonl line %d: invalid outcome", i+1)
			}
		}
	}
	if r.Attempts != nil {
		if err := r.checkAttempts(); err != nil {
			return err
		}
	}
	if r.selection != nil {
		return r.selectedMetrics()
	}
	if r.Summary != nil {
		return errors.New("summary.json requires a selection in metadata.json")
	}
	return r.historyMetrics()
}

func (r *report) checkAttempts() error {
	type attemptID struct {
		job string
		n   int
	}
	attempts := make(map[attemptID]*ts.Attempt, len(r.Attempts))
	for i := range r.Attempts {
		a := &r.Attempts[i]
		id := attemptID{a.JobID, a.Attempt}
		if attempts[id] != nil || a.Cost != nil && *a.Cost < 0 {
			return fmt.Errorf("attempts.jsonl line %d: duplicate or invalid attempt", i+1)
		}
		if d := a.Resolution; d != nil {
			if d.JobID != a.JobID || d.Attempt != a.Attempt || d.Cost == nil || *d.Cost < 0 || a.Cost != nil {
				return fmt.Errorf("attempts.jsonl line %d: inconsistent resolution", i+1)
			}
		} else if !a.Resolved.IsZero() {
			return fmt.Errorf("attempts.jsonl line %d: missing resolution", i+1)
		}
		attempts[id] = a
	}
	for _, e := range r.Evidence {
		for n := 1; n <= e.Attempt; n++ {
			id := attemptID{e.Job.ID, n}
			a := attempts[id]
			if a == nil {
				return fmt.Errorf("attempts.jsonl: missing attempt %d for job %q", n, id.job)
			}
			delete(attempts, id)
			if n != e.Attempt {
				continue
			}
			cost := a.Cost
			if a.Resolution != nil {
				cost = a.Resolution.Cost
			}
			if !a.Started.Equal(e.Started) || !a.Ended.Equal(e.Ended) || a.ResponseID != e.ResponseID ||
				!reflect.DeepEqual(a.Outcome, e.Outcome) || !reflect.DeepEqual(cost, e.Cost) {
				return fmt.Errorf("attempts.jsonl: latest attempt disagrees with evidence for job %q", id.job)
			}
		}
	}
	if len(attempts) != 0 {
		return errors.New("attempts.jsonl: unexpected attempt outside evidence")
	}
	return nil
}

// A selected export has exactly one numeric decision per applicable job and
// scorer. Key revisions may vary across cases within the same scorer.
func (r *report) selectedMetrics() error {
	s := r.selection
	if r.Summary == nil {
		return errors.New("metadata.json: selection requires summary.json")
	}
	if len(s.Keys) != len(r.Plan.Cases) {
		return errors.New("metadata.json: selection must cover exactly the planned cases")
	}
	keys := make(map[string]map[string]ts.KeyIdentity)
	applicable := make(map[string]int)
	for _, c := range r.Plan.Cases {
		if len(s.Keys[c.ID]) == 0 {
			return fmt.Errorf("metadata.json: no keys selected for case %q", c.ID)
		}
		keys[c.ID] = make(map[string]ts.KeyIdentity)
		for _, k := range s.Keys[c.ID] {
			if _, ok := keys[c.ID][k.Scorer]; ok {
				return fmt.Errorf("metadata.json: duplicate scorer for case %q", c.ID)
			}
			keys[c.ID][k.Scorer] = k
			applicable[k.Scorer] += r.Plan.Config.Repeats
		}
	}
	responses := make(map[string]string, len(r.Evidence))
	expected := 0
	for _, e := range r.Evidence {
		if e.State != ts.Complete || e.Outcome == nil || e.Outcome.Limit != "" {
			return fmt.Errorf("incomplete selected job %q", e.Job.ID)
		}
		responses[e.ResponseID] = e.Job.CaseID
		expected += len(keys[e.Job.CaseID])
	}
	if len(r.Grades) != expected {
		return fmt.Errorf("grades.jsonl: expected %d selected decisions", expected)
	}
	for i, g := range r.Grades {
		k, ok := keys[responses[g.ResponseID]][g.Scorer]
		if !ok || g.Score == nil || g.Revision != s.Revision || g.KeyRevision != k.KeyRevision || g.KeyDigest != k.KeyDigest {
			return fmt.Errorf("grades.jsonl line %d: grade does not match selection", i+1)
		}
	}
	// SummarizeChecked rejects duplicate response/scorer pairs, so the count
	// and membership checks above establish complete coverage.
	summaries, err := ts.SummarizeChecked(r.Plan, r.Evidence, r.Grades)
	if err != nil {
		return fmt.Errorf("invalid evidence or selected grades: %w", err)
	}
	// Compare all fields, including explicit zero counts and null estimates.
	want, err := json.Marshal(summaries)
	if err != nil {
		return err
	}
	canonical := jsontext.Value(want)
	if canonical.Canonicalize() != nil || r.Summary.Canonicalize() != nil || !bytes.Equal(canonical, r.Summary) {
		return errors.New("summary.json: does not match selected grades")
	}
	for _, m := range summaries {
		r.Metrics = append(r.Metrics, metric{Summary: m, Revision: s.Revision, Applicable: applicable[m.Scorer]})
	}
	return nil
}

// SummarizeChecked validates the trace, response identities and grade references
// and expects one decision per response and scorer. Give each distinct
// history its own temporary scorer ID so revision labels can never collide.
func (r *report) historyMetrics() error {
	grades := make([]ts.Grade, len(r.Grades))
	groups := make(map[[3]string]string)
	labels := make(map[string][3]string)
	for i, g := range r.Grades {
		key := [3]string{g.Scorer, g.Revision, g.KeyRevision}
		if _, ok := groups[key]; !ok {
			id := strconv.Itoa(len(groups))
			groups[key], labels[id] = id, key
		}
		g.Scorer = groups[key]
		grades[i] = g
	}
	summaries, err := ts.SummarizeChecked(r.Plan, r.Evidence, grades)
	if err != nil {
		return fmt.Errorf("invalid evidence or grade history: %w", err)
	}
	for _, s := range summaries {
		key := labels[s.Scorer]
		s.Scorer = key[0]
		r.Metrics = append(r.Metrics, metric{Summary: s, Revision: key[1], KeyRevision: key[2]})
	}
	return nil
}

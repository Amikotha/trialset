package trialset_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/score"
)

// Unimplemented methods panic if an offline operation tries to dispatch work.
type offlineStore struct {
	ts.Store
	rows   []ts.Evidence
	grades []ts.Grade
}

func (*offlineStore) Register(context.Context, ts.Manifest) error { return nil }

func (s *offlineStore) Evidence(context.Context, string) ([]ts.Evidence, error) {
	return s.rows, nil
}

func (s *offlineStore) SaveGrades(_ context.Context, grades []ts.Grade) error {
	s.grades = append(s.grades, grades...)
	return nil
}

func (s *offlineStore) Grades(context.Context, string) ([]ts.Grade, error) {
	return s.grades, nil
}

func offlineFixture(t *testing.T, states ...ts.State) (*offlineStore, ts.Manifest, []ts.Key) {
	t.Helper()
	return offlineRepeats(t, 1, states...)
}

func offlineRepeats(t *testing.T, repeats int, states ...ts.State) (*offlineStore, ts.Manifest, []ts.Key) {
	t.Helper()
	p := ts.Profile{
		ID: "p", Revision: "v1", Protocol: ts.Echo, Model: "echo", MaxOutput: 8,
		Account: "local", Currency: "USD", InputBound: 100, Pool: "local", RPM: 60, TPM: 10000, Concurrency: 1,
	}
	cfg := ts.Config{Schema: ts.Schema, Experiment: "offline", Revision: "v1", Repeats: repeats, Profiles: []ts.Profile{p}}
	var cases []ts.Case
	var keys []ts.Key
	for i := range states {
		id := fmt.Sprintf("q%d", i)
		cases = append(cases, ts.Case{ID: id, Messages: []ts.Message{{Role: "user", Content: "A\nB"}}})
		keys = append(keys, ts.Key{CaseID: id, Scorer: "exact", Revision: "k1", Reference: new("A\nB")})
	}
	m, err := ts.Plan(cfg, cases)
	if err != nil {
		t.Fatal(err)
	}
	s := &offlineStore{}
	for i, job := range m.Jobs {
		e := ts.Evidence{Schema: ts.Schema, Job: job, State: states[i/repeats]}
		if e.State == ts.Complete {
			e.Attempt = 1
			e.Outcome = &ts.Outcome{Kind: ts.Accepted, Text: "A\nB", InputTokens: new(int64(3))}
			e.ResponseID, err = ts.ResponseID(job.ID, e.Attempt, *e.Outcome)
			if err != nil {
				t.Fatal(err)
			}
		}
		s.rows = append(s.rows, e)
	}
	return s, m, keys
}

func TestScoreRejectsInvalidKeysBeforeCallbacks(t *testing.T) {
	s, m, keys := offlineFixture(t, ts.Complete, ts.Pending)
	fn := func(context.Context, ts.Evidence, string) (ts.Result, error) {
		t.Fatal("scorer invoked")
		return ts.Result{}, nil
	}
	missingRef, unknownScorer := keys[1], keys[1]
	missingRef.Reference = nil
	unknownScorer.Scorer = "other"
	for name, bad := range map[string][]ts.Key{
		"missing pending case": keys[:1],
		"duplicate":            {keys[0], keys[1], keys[0]},
		"nil reference":        {keys[0], missingRef},
		"scorer":               {keys[0], unknownScorer},
	} {
		if err := ts.ValidateKeys(m, bad, map[string]ts.Scorer{"exact": fn}); err == nil {
			t.Errorf("validated %s", name)
		}
		if _, err := ts.Score(t.Context(), s, m, bad, "r1", map[string]ts.Scorer{"exact": fn}); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestScoringDecisionLimit(t *testing.T) {
	s, m, keys := offlineRepeats(t, 1000, ts.Pending)
	scorers := map[string]ts.Scorer{"exact": score.Exact}
	for i := 1; i <= 1000; i++ {
		k := keys[0]
		k.Scorer = fmt.Sprintf("scorer%d", i)
		scorers[k.Scorer] = score.Exact
		keys = append(keys, k)
	}
	if err := ts.ValidateKeys(m, keys[:1000], scorers); err != nil {
		t.Fatalf("rejected one million decisions: %v", err)
	}
	if ts.ValidateKeys(m, keys, scorers) == nil {
		t.Fatal("validated more than one million decisions")
	}
	if _, err := ts.Score(t.Context(), s, m, keys, "r1", scorers); err == nil {
		t.Fatal("accepted oversized scoring plan with pending jobs")
	}
}

func TestScoreUngradedAndIsolated(t *testing.T) {
	s, m, keys := offlineFixture(t, ts.Complete, ts.Complete, ts.Complete, ts.Pending)
	keys = append(keys, ts.Key{CaseID: "q0", Scorer: "other", Reference: new("B"), Revision: "k2"})
	fn := func(_ context.Context, row ts.Evidence, ref string) (ts.Result, error) {
		switch row.Job.CaseID {
		case "q0":
			row.Outcome.Text = "changed"
			*row.Outcome.InputTokens = 9
			return ts.Result{Score: 1, Extracted: ref}, errors.New("private error")
		case "q1":
			return ts.Result{Score: math.NaN()}, nil
		default:
			return ts.Result{Reason: "\xff"}, nil
		}
	}
	grades, err := ts.Score(t.Context(), s, m, keys, "r1", map[string]ts.Scorer{"exact": fn, "other": score.Contains})
	if err != nil || len(grades) != 4 || !reflect.DeepEqual(grades, s.grades) {
		t.Fatalf("score = %+v, %v", grades, err)
	}
	if out := s.rows[0].Outcome; out.Text != "A\nB" || *out.InputTokens != 3 {
		t.Fatal("callback altered stored evidence")
	}
	if g := grades[1]; g.Scorer != "other" || g.KeyRevision != "k2" || g.Score == nil || *g.Score != 1 {
		t.Fatalf("other scorer affected by error: %+v", g)
	}
	for i, want := range map[int]string{0: "scorer_error", 2: "invalid_result", 3: "invalid_result"} {
		g := grades[i]
		if g.Status != "ungraded" || g.Score != nil || g.Reason != want || g.Extracted != "" {
			t.Errorf("invalid ungraded record: %+v", g)
		}
	}
}

func TestScoreCancellation(t *testing.T) {
	s, m, keys := offlineFixture(t, ts.Complete)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fn := func(context.Context, ts.Evidence, string) (ts.Result, error) {
		cancel()
		return ts.Result{}, ctx.Err()
	}
	if _, err := ts.Score(ctx, s, m, keys, "v1", map[string]ts.Scorer{"exact": fn}); !errors.Is(err, context.Canceled) || len(s.grades) != 0 {
		t.Fatalf("canceled batch: grades = %+v, err = %v", s.grades, err)
	}
}

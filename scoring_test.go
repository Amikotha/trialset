package trialset_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/provider/echo"
	"github.com/shanthropic/trialset/score"
	"github.com/shanthropic/trialset/store/sqlite"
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

func TestScoreImmutableBatch(t *testing.T) {
	ctx := t.Context()
	_, m, keys := offlineFixture(t, ts.Pending, ts.Pending)
	keys = append(keys, ts.Key{CaseID: "q0", Scorer: "contains", Reference: new("B"), Revision: "k1"})
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "grades.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := ts.Run(ctx, s, m, map[string]ts.Provider{"p": echo.Provider{}}, ts.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	run := func() ([]ts.Grade, error) {
		return ts.Score(ctx, s, m, keys, "v1", score.Builtins())
	}
	keys[1].Reference = new("wrong")
	first, err := run()
	if err != nil || len(first) != 3 || first[0].Scorer != "contains" || first[1].Scorer != "exact" {
		t.Fatalf("initial grades = %+v, %v", first, err)
	}
	if again, err := run(); err != nil || !reflect.DeepEqual(again, first) {
		t.Fatalf("idempotent rescore = %+v, %v", again, err)
	}
	// The first exact grade is new. The second conflicts even though both
	// references score zero. A single SaveGrades transaction must roll back.
	keys[0].Revision = "k2"
	keys[1].Reference = new("also wrong")
	if got, err := run(); err == nil || got != nil {
		t.Fatalf("accepted changed key without a revision: %+v, %v", got, err)
	}
	if saved, err := s.Grades(ctx, m.ID); err != nil || !reflect.DeepEqual(saved, first) {
		t.Fatalf("conflict changed stored grades: %+v, %v", saved, err)
	}
	keys[1].Revision = "k2"
	if _, err := run(); err != nil {
		t.Fatal(err)
	}
	if saved, err := s.Grades(ctx, m.ID); err != nil || len(saved) != 5 {
		t.Fatalf("revised grades: %+v, %v", saved, err)
	}
}

func TestSelectGrades(t *testing.T) {
	s, m, keys := offlineFixture(t, ts.Complete, ts.Complete)
	keys = append(keys, ts.Key{CaseID: "q0", Scorer: "contains", Reference: new("missing"), Revision: "k2"})
	want, err := ts.Score(t.Context(), s, m, keys, "v1", score.Builtins())
	if err != nil || len(want) != 3 || *want[0].Score != 0 || *want[1].Score != 1 {
		t.Fatalf("grades: %+v, %v", want, err)
	}
	old := want[0]
	old.KeyRevision, old.KeyDigest = "k1", "old"
	history := append(slices.Clone(want), old)
	slices.Reverse(history)
	if got, err := ts.SelectGrades(m, s.rows, history, keys, "v1"); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("selection: %+v, %v", got, err)
	}
	for name, edit := range map[string]func(*ts.Grade){
		"digest":   func(g *ts.Grade) { g.KeyDigest = "wrong" },
		"key":      func(g *ts.Grade) { g.KeyRevision = "k3" },
		"scorer":   func(g *ts.Grade) { g.Scorer = "other" },
		"revision": func(g *ts.Grade) { g.Revision = "v2" },
		"null":     func(g *ts.Grade) { g.Status, g.Score = "ungraded", nil },
	} {
		bad := slices.Clone(want)
		edit(&bad[0])
		if got, err := ts.SelectGrades(m, s.rows, bad, keys, "v1"); err == nil || got != nil {
			t.Errorf("accepted %s", name)
		}
	}
	if _, err := ts.SelectGrades(m, s.rows, append(history, want[0]), keys, "v1"); err == nil {
		t.Fatal("accepted duplicate grade")
	}
	s.rows[0] = ts.Evidence{Schema: ts.Schema, Job: m.Jobs[0], State: ts.Pending}
	if _, err := ts.SelectGrades(m, s.rows, want[2:], keys, "v1"); err == nil {
		t.Fatal("accepted incomplete manifest")
	}
}

func TestSummarize(t *testing.T) {
	s, m, keys := offlineRepeats(t, 2, ts.Complete, ts.Complete)
	// One ungraded repeat: case means are 0.5 and 1.0, with equal weight.
	keys = append(keys, ts.Key{CaseID: "q0", Scorer: "bad", Reference: new(""), Revision: "k1"})
	fn := func(_ context.Context, e ts.Evidence, ref string) (ts.Result, error) {
		if ref == "" || e.Job == m.Jobs[3] {
			return ts.Result{}, errors.New("ungraded")
		}
		if e.Job.Repeat == 1 {
			return ts.Result{Score: 1}, nil
		}
		return ts.Result{Score: 0}, nil
	}
	grades, err := ts.Score(t.Context(), s, m, keys, "v1", map[string]ts.Scorer{"bad": fn, "exact": fn})
	if err != nil {
		t.Fatal(err)
	}
	got := ts.Summarize(m, s.rows, grades)
	if len(got) != 2 || got[0].Scorer != "bad" || got[0].Mean != nil || got[0].StdErr != nil {
		t.Fatalf("summaries: %+v", got)
	}
	b := got[1]
	if b.ProfileID != "p" || b.Graded != 3 || b.Ungraded != 1 || b.Cases != 2 || *b.Mean != 0.75 || *b.StdErr != 0.25 {
		t.Errorf("unexpected summary: %+v", b)
	}
}

// These tests use only the public Go API, a real on-disk store, and local
// providers. A subprocess exits inside Generate to exercise crash recovery.
package integration_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/provider/echo"
	"github.com/shanthropic/trialset/score"
	"github.com/shanthropic/trialset/store/sqlite"
)

type generate func(context.Context, ts.Request) ts.Outcome

func (g generate) Generate(ctx context.Context, r ts.Request) ts.Outcome { return g(ctx, r) }

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func fixture(t *testing.T) (ts.Config, []ts.Case, []ts.Key) {
	t.Helper()
	open := func(name string) *os.File {
		f := must(os.Open(filepath.Join("..", "examples", "offline", name)))
		t.Cleanup(func() { f.Close() })
		return f
	}
	return must(ts.LoadConfig(open("config.json"))), must(ts.LoadCases(open("cases.jsonl"))), must(ts.LoadKeys(open("keys.jsonl")))
}

func decodeRows[T any](t *testing.T, data []byte) []T {
	t.Helper()
	var rows []T
	for line := range bytes.Lines(data) {
		var row T
		if err := json.Unmarshal(line, &row, json.RejectUnknownMembers(true)); err != nil {
			t.Fatalf("decode %T row %d: %v", row, len(rows)+1, err)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestCollectResumeExtendRescore(t *testing.T) {
	ctx := t.Context()
	cfg, cases, keys := fixture(t)
	first := must(ts.Plan(cfg, cases[:2]))
	db := must(sqlite.Open(filepath.Join(t.TempDir(), "log.db")))
	defer db.Close()
	var calls atomic.Int32
	providers := map[string]ts.Provider{"local": generate(func(ctx context.Context, r ts.Request) ts.Outcome {
		calls.Add(1)
		return echo.Provider{}.Generate(ctx, r)
	})}
	run := func(m ts.Manifest) ts.Report { return must(ts.Run(ctx, db, m, providers, ts.RunOptions{})) }
	if run(first).Completed != 2 || run(first).Completed != 2 || calls.Load() != 2 {
		t.Fatal("completed jobs were missed or replayed")
	}
	drift := must(ts.Plan(cfg, cases))
	if _, err := ts.Run(ctx, db, drift, providers, ts.RunOptions{}); err == nil || calls.Load() != 2 {
		t.Fatal("same revision accepted drift")
	}
	cfg.Revision = "batch-2"
	full := must(ts.Plan(cfg, cases))
	if run(full).Completed != 3 || calls.Load() != 3 {
		t.Fatal("new revision should reuse two saved responses")
	}
	failing := func(context.Context, ts.Evidence, string) (ts.Result, error) {
		return ts.Result{}, errors.New("private diagnostic")
	}
	grades := must(ts.Score(ctx, db, full, keys, "v1", map[string]ts.Scorer{"exact": failing}))
	if len(grades) != 3 || grades[0].Score != nil || grades[0].Status != "ungraded" {
		t.Fatalf("failed scorer: %+v", grades)
	}
	must(ts.Score(ctx, db, full, keys, "v2", map[string]ts.Scorer{"exact": score.Exact}))
	wantScores := []float64{1, 0, 1}
	if len(must(db.Grades(ctx, full.ID))) != 6 || calls.Load() != 3 {
		t.Fatal("rescoring lost history or regenerated answers")
	}
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	for _, dir := range []string{a, b} {
		if err := ts.Export(ctx, db, full, dir, "v2"); err != nil {
			t.Fatal(err)
		}
	}
	readStable := func(name string) []byte {
		t.Helper()
		data := must(os.ReadFile(filepath.Join(a, name)))
		if !bytes.Equal(data, must(os.ReadFile(filepath.Join(b, name)))) {
			t.Fatalf("unstable %s", name)
		}
		return data
	}
	plan := must(ts.LoadManifest(bytes.NewReader(readStable("plan.json"))))
	if plan.ID != full.ID {
		t.Fatalf("exported manifest %s, want %s", plan.ID, full.ID)
	}
	evidence := decodeRows[ts.Evidence](t, readStable("evidence.jsonl"))
	exported := decodeRows[ts.Grade](t, readStable("grades.jsonl"))
	if len(evidence) != len(full.Jobs) || len(exported) != len(wantScores) {
		t.Fatalf("exported %d evidence rows and %d grades", len(evidence), len(exported))
	}
	for i, job := range full.Jobs {
		e, g := evidence[i], exported[i]
		if e.Job != job || e.State != ts.Complete || e.Outcome == nil || e.Attempt != 1 ||
			e.ResponseID != must(ts.ResponseID(job.ID, e.Attempt, *e.Outcome)) {
			t.Fatalf("exported evidence row %d for job %s: %+v", i+1, job.ID, e)
		}
		if g.ResponseID != e.ResponseID || g.Revision != "v2" ||
			g.Status != "graded" || g.Score == nil || *g.Score != wantScores[i] {
			t.Fatalf("exported grade row %d for response %s: %+v", i+1, e.ResponseID, g)
		}
	}
}

func paidFixture(t *testing.T) ts.Manifest {
	cfg, cases, _ := fixture(t)
	p := &cfg.Profiles[0]
	p.Protocol = ts.Chat
	p.Temperature = new(0.0)
	p.EndpointHash = strings.Repeat("b", 64)
	p.InputPrice, p.OutputPrice = 1, 2
	p.Concurrency = 2
	p.Cap = must(p.Cost(p.InputBound, p.MaxOutput))
	return must(ts.Plan(cfg, cases[:1]))
}

func TestExitDuringGeneration(t *testing.T) {
	ctx := t.Context()
	m := paidFixture(t)
	if path := os.Getenv("TRIALSET_TEST_ABRUPT_DB"); path != "" && os.Args[len(os.Args)-1] == "trialset-exit-helper" {
		db := must(sqlite.Open(path))
		provider := generate(func(context.Context, ts.Request) ts.Outcome { os.Exit(42); return ts.Outcome{} })
		_, err := ts.Run(ctx, db, m, map[string]ts.Provider{"local": provider}, ts.RunOptions{})
		t.Fatalf("expected process exit: %v", err)
	}
	path := filepath.Join(t.TempDir(), "answers.db")
	cmd := exec.CommandContext(ctx, must(os.Executable()), "-test.run=^TestExitDuringGeneration$", "--", "trialset-exit-helper")
	cmd.Env = append(cmd.Environ(), "TRIALSET_TEST_ABRUPT_DB="+path)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("subprocess: %s: %v", output, err)
	}
	db := must(sqlite.Open(path))
	defer db.Close()
	var calls atomic.Int32
	providers := map[string]ts.Provider{"local": generate(func(_ context.Context, r ts.Request) ts.Outcome {
		calls.Add(1)
		return ts.Outcome{Kind: ts.Accepted, ServedModel: r.Model, Text: "done", Finish: "stop"}
	})}
	run := func() ts.Report { return must(ts.Run(ctx, db, m, providers, ts.RunOptions{})) }
	r := run()
	if calls.Load() != 0 || r.Blocked != 1 || len(r.Unsettled) != 1 || r.Balances[0].Held != m.Jobs[0].Reserve {
		t.Fatalf("unsafe resume: %+v", r)
	}
	cost := int64(0)
	resolution := ts.Resolution{JobID: m.Jobs[0].ID, Attempt: 1, Cost: &cost, Reason: "confirmed no generation", Evidence: "support ticket 42", Retry: true}
	if ts.Resolve(ctx, db, m, resolution) == nil {
		t.Fatal("retry without confirmation accepted")
	}
	resolution.NoGeneration = true
	if err := ts.Resolve(ctx, db, m, resolution); err != nil {
		t.Fatal(err)
	}
	r = run()
	if calls.Load() != 1 || r.Completed != 1 || len(r.Unsettled) != 1 || r.Balances[0].Held != m.Jobs[0].Reserve {
		t.Fatalf("missing usage lost: %+v", r)
	}
	cost = 4
	resolution = ts.Resolution{JobID: m.Jobs[0].ID, Attempt: 2, Cost: &cost, Reason: "statement", Evidence: "invoice 123"}
	if err := ts.Resolve(ctx, db, m, resolution); err != nil {
		t.Fatal(err)
	}
	r = run()
	if calls.Load() != 1 || r.Completed != 1 || len(r.Unsettled) != 0 || r.Balances[0].Held != 0 || r.Balances[0].Settled != cost {
		t.Fatalf("incorrect settlement: %+v", r)
	}
}

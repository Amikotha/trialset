package sqlite

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/score"
)

func TestProgressIncludesContinuedTurns(t *testing.T) {
	f := setup(t, profile())
	c := f.m.Cases[0]
	c.FollowUps = []string{"again", "last"}
	cfg := f.m.Config
	cfg.Revision = "dialogue"
	m, err := ts.Plan(cfg, []ts.Case{c})
	check(t, err)
	check(t, f.Register(f.ctx, m))
	f.m = m
	id := m.Jobs[0].ID
	if _, err := f.Progress(f.ctx, "absent"); err == nil {
		t.Fatal("missing job returned progress")
	}
	for n := 1; n <= 4; n++ {
		at := time.Duration(n) * time.Second
		f.claim(0, at, n, "")
		o := answer()
		switch n {
		case 1, 3:
			o.Kind, o.Finish = ts.Continued, "stop"
			o.Next = &ts.Continuation{Messages: []ts.Message{{Role: "user", Content: c.FollowUps[n/2]}}}
		case 2:
			o = ts.Outcome{Kind: ts.Limited, RetryAfter: time.Millisecond}
		}
		check(t, f.Finish(f.ctx, id, n, o, epoch.Add(at)))
		e, err := f.Progress(f.ctx, id)
		check(t, err)
		if !reflect.DeepEqual(e, f.evidence(0)) || e.Job != m.Jobs[0] || e.Attempt != n || e.Outcome.Kind != o.Kind || len(e.Turns) != (n+1)/2 {
			t.Fatalf("attempt %d: %+v", n, e)
		}
		for i, turn := range e.Turns {
			if turn.Attempt != 2*i+1 || turn.Cost == nil || *turn.Cost != 5 || turn.Outcome.Next.Messages[0].Content != c.FollowUps[i] {
				t.Fatalf("turn %d: %+v", i, turn)
			}
		}
	}
}

type auditProvider struct{}

func (auditProvider) Generate(context.Context, ts.Request) ts.Outcome { return answer() }

func TestScoringProvenanceTransaction(t *testing.T) {
	f := setup(t, profile())
	f.claim(0, 0, 1, "")
	check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, answer(), epoch))
	keys := []ts.Key{
		{CaseID: "z", Scorer: "custom", Revision: "k1", Reference: new("private")},
		{CaseID: "a", Scorer: "custom", Revision: "k1", Reference: new("private")},
	}
	scorers := map[string]ts.Scorer{"custom": score.Exact}
	run := func() ([]ts.Grade, error) { return ts.Score(f.ctx, f.Store, f.m, keys, "rule", scorers) }
	_, err := f.db.Exec(`CREATE TEMP TRIGGER fail_event BEFORE INSERT ON provenance
		BEGIN SELECT RAISE(ABORT,'event failure'); END`)
	check(t, err)
	if _, err := run(); err == nil {
		t.Fatal("ignored provenance failure")
	}
	_, err = f.db.Exec(`DROP TRIGGER fail_event`)
	check(t, err)
	_, saved, audit, err := f.AuditSnapshot(f.ctx, f.m.ID)
	check(t, err)
	if len(saved) != 0 || len(audit.Events) != 0 {
		t.Fatal("failed event left a partial batch")
	}
	scorers["custom"] = func(context.Context, ts.Evidence, string) (ts.Result, error) {
		*keys[0].Reference = "changed"
		scorers["custom"] = score.Exact
		return ts.Result{Score: 1}, nil
	}
	grades, err := run()
	check(t, err)
	if _, err := run(); err == nil {
		t.Fatal("accepted conflicting grade")
	}
	_, saved, audit, err = f.AuditSnapshot(f.ctx, f.m.ID)
	check(t, err)
	if len(audit.Events) != 1 || len(grades) != 1 || !reflect.DeepEqual(saved, grades) {
		t.Fatal("grade conflict changed the committed batch or event history")
	}
	e := audit.Events[0]
	if len(e.Keys["z"]) != 1 || e.Keys["z"][0].KeyDigest != grades[0].KeyDigest || !strings.HasPrefix(e.Scorers["custom"], "sha256:") {
		t.Fatal("event used the callback's modified scoring inputs")
	}
}

func TestAuditStagedOutcome(t *testing.T) {
	p := profile()
	f := setup(t, p)
	f.claim(0, 0, 1, "")
	job, staged := f.m.Jobs[0].ID, answer()
	check(t, f.Stage(f.ctx, job, 1, staged))
	rows, _, audit, err := f.AuditSnapshot(f.ctx, f.m.ID)
	check(t, err)
	if len(audit.Attempts) != 1 || !reflect.DeepEqual(audit.Attempts[0].Staged, &staged) ||
		audit.Attempts[0].ActualTokens != nil || rows[0].Outcome != nil {
		t.Fatal("staged outcome was lost or treated as final")
	}
	final := staged
	final.Limit = "turns"
	check(t, f.Finish(f.ctx, job, 1, final, epoch))
	f.reopen()
	_, _, audit, err = f.AuditSnapshot(f.ctx, f.m.ID)
	check(t, err)
	a := audit.Attempts[0]
	if !reflect.DeepEqual(a.Staged, &staged) || !reflect.DeepEqual(a.Outcome, &final) ||
		a.Tokens != p.InputBound+p.MaxOutput || a.ActualTokens == nil || *a.ActualTokens != 2 {
		t.Fatal("audit lost staged or final data, quota weight or measured usage")
	}
	keys := []ts.Key{
		{CaseID: "z", Scorer: "exact", Revision: "k1", Reference: &staged.Text},
		{CaseID: "a", Scorer: "exact", Revision: "k1", Reference: &staged.Text},
	}
	grades, err := ts.Score(f.ctx, f.Store, f.m, keys, "rule", score.Builtins())
	check(t, err)
	if len(grades) != 1 || grades[0].Score != nil || grades[0].Reason != "incomplete: turns" {
		t.Fatal("scoring ignored the final outcome's limit")
	}
}

func TestAuditResumptionScope(t *testing.T) {
	p := profile()
	f := setup(t, p)
	newer, other := p, p
	newer.Revision = "2"
	other.ID, other.Account = "other", "elsewhere"
	check(t, f.Register(f.ctx, plan(t, "2", newer, other)))
	_, err := f.db.Exec(`INSERT INTO resumptions(account,profile,recorded,reason)
		SELECT account,id,99,revision FROM profiles ORDER BY id`)
	check(t, err)
	_, err = f.db.Exec(`INSERT INTO resumptions(account,recorded,reason) SELECT id,88,'paid' FROM accounts`)
	check(t, err)
	_, _, audit, err := f.AuditSnapshot(f.ctx, f.m.ID)
	check(t, err)
	want := []ts.Resumption{
		{Account: p.Account, Profile: p.ID, Recorded: instant(99), Reason: p.Revision},
		{Account: p.Account, Recorded: instant(88), Reason: "paid"},
	}
	if !reflect.DeepEqual(audit.Resumptions, want) {
		t.Fatal("expected only the exact profile and account resumptions in insertion order")
	}
}

func TestAuditExportSharedJobs(t *testing.T) {
	p := profile()
	p.TokenLimit, p.LimitMode, p.RPM = 100, "usage", 60000
	f := setup(t, p)
	job := f.m.Jobs[0].ID
	f.claim(0, 0, 1, "")
	check(t, f.Finish(f.ctx, job, 1, ts.Outcome{Kind: ts.Unknown, RetryAfter: time.Second}, epoch))
	r := ts.Resolution{JobID: job, Attempt: 1, Cost: new(int64), Reason: "reviewed", Evidence: "private receipt", NoGeneration: true, Retry: true}
	check(t, f.Resolve(f.ctx, r))
	_, err := ts.Run(f.ctx, f.Store, f.m, map[string]ts.Provider{p.ID: auditProvider{}}, ts.RunOptions{Workers: 50})
	check(t, err)
	keys := []ts.Key{
		{CaseID: "z", Scorer: "other", Revision: "k2", Reference: new("private reference")},
		{CaseID: "z", Scorer: "exact", Revision: "k1", Reference: new("private reference")},
		{CaseID: "a", Scorer: "unrelated", Revision: "k3", Reference: new("private reference")},
	}
	_, err = ts.Score(f.ctx, f.Store, f.m, keys, "rule", map[string]ts.Scorer{
		"exact": score.Exact, "unrelated": score.Exact,
		"other": func(context.Context, ts.Evidence, string) (ts.Result, error) { return ts.Result{}, nil },
	})
	check(t, err)
	balances, err := f.Balances(f.ctx)
	check(t, err)
	if b := balances[0]; b.Tokens != 4 || b.TokenLimit != p.TokenLimit || b.LimitMode != p.LimitMode {
		t.Fatal(b)
	}
	cfg := f.m.Config
	cfg.Revision = "subset"
	m, err := ts.Plan(cfg, f.m.Cases[:1])
	check(t, err)
	check(t, f.Register(f.ctx, m))
	f.reopen()
	rows, grades, audit, err := f.AuditSnapshot(f.ctx, m.ID)
	check(t, err)
	if len(rows) != 1 || len(grades) != 2 || len(audit.Attempts) != 2 || len(audit.Events) != 2 ||
		!reflect.DeepEqual(audit.SharedJobs[f.m.ID], []string{job}) || audit.ManifestID != m.ID {
		t.Fatalf("unexpected snapshot: %d rows, %d grades, %d attempts, %d events", len(rows), len(grades), len(audit.Attempts), len(audit.Events))
	}
	a, b := audit.Attempts[0], audit.Attempts[1]
	if a.JobID != job || a.Cost != nil || a.RetryNS != int64(time.Second) || !reflect.DeepEqual(a.Resolution, &r) || a.Resolved.IsZero() ||
		b.Attempt != 2 || b.ResponseID != rows[0].ResponseID || b.ActualTokens == nil || *b.ActualTokens != 2 {
		t.Fatal(a, b)
	}
	run, scoring := audit.Events[0], audit.Events[1]
	if run.ManifestID != f.m.ID || run.Recorded.IsZero() || run.Build.GoVersion != runtime.Version() || run.Protocols[p.ID].Protocol != p.Protocol ||
		run.Options.Workers != 2 || run.Options.Timeout != "1m0s" || run.Options.MaxWait != "30s" || scoring.ScoringRevision != "rule" ||
		len(scoring.Keys) != 1 || len(scoring.Keys["z"]) != 2 || scoring.Keys["z"][0].KeyDigest != grades[0].KeyDigest || !strings.HasPrefix(scoring.Scorers["other"], "sha256:") {
		t.Fatal("missing run or scoring provenance")
	}
	var previous []byte
	for range 2 {
		dir := filepath.Join(t.TempDir(), "out")
		check(t, ts.Export(f.ctx, f.Store, m, dir, ""))
		metadata, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
		check(t, err)
		want, err := json.Marshal(audit, json.Deterministic(true))
		check(t, err)
		if !bytes.Equal(metadata, append(want, '\n')) || bytes.Contains(metadata, []byte("private")) || bytes.Contains(metadata, []byte("unrelated")) {
			t.Fatal("metadata changed or leaked private fields")
		}
		history, err := os.ReadFile(filepath.Join(dir, "attempts.jsonl"))
		check(t, err)
		if bytes.Count(history, []byte{'\n'}) != 2 || !bytes.Contains(history, []byte(r.Evidence)) || previous != nil && !bytes.Equal(history, previous) {
			t.Fatal("unstable or incomplete attempt history")
		}
		previous = history
	}
}

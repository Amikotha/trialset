package viewer

import (
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
)

const hostile = "</script><img src=x onerror=alert(1)>&\u2028東京"

func plan(t *testing.T, ids ...string) ts.Manifest {
	t.Helper()
	var cases []ts.Case
	for _, id := range ids {
		cases = append(cases, ts.Case{ID: id, Messages: []ts.Message{{Role: "user", Content: hostile}}})
	}
	m, err := ts.Plan(ts.Config{Schema: ts.Schema, Experiment: "sample", Revision: "batch", Profiles: []ts.Profile{{
		ID: "local", Revision: "v1", Protocol: ts.Echo, Model: "echo", MaxOutput: 10, Account: "offline",
		Currency: "USD", InputBound: 128, Pool: "test", Concurrency: 1, RPM: 10, TPM: 1000,
	}}}, cases)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func fixture(t *testing.T) (string, ts.Evidence, ts.Grade) {
	t.Helper()
	dir := t.TempDir()
	m := plan(t, "a")
	o := ts.Outcome{Kind: ts.Accepted, Text: hostile, ServedModel: "echo"}
	id, err := ts.ResponseID(m.Jobs[0].ID, 1, o)
	if err != nil {
		t.Fatal(err)
	}
	e := ts.Evidence{Schema: ts.Schema, Job: m.Jobs[0], State: ts.Complete, Attempt: 1, ResponseID: id, Outcome: &o, Cost: new(int64(9007199254740993))}
	g := ts.Grade{Schema: ts.Schema, ResponseID: id, Revision: "v1", KeyRevision: "a", KeyDigest: "first", Scorer: "exact", Score: new(float64), Status: "graded", Reason: hostile}
	write(t, dir, "plan.json", m)
	write(t, dir, "evidence.jsonl", e)
	write(t, dir, "grades.jsonl", g)
	return dir, e, g
}

func write(t *testing.T, dir, name string, rows ...any) {
	t.Helper()
	var lines []byte
	for _, row := range rows {
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(append(lines, b...), '\n')
	}
	if err := os.WriteFile(filepath.Join(dir, name), lines, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineHTML(t *testing.T) {
	dir, e, g := fixture(t)
	other := g
	other.KeyRevision, other.KeyDigest, other.Score = "b", "second", new(1.0)
	write(t, dir, "grades.jsonl", g, other)
	write(t, dir, "metadata.json", map[string]uint64{hostile: 18446744073709551615})
	write(t, dir, "attempts.jsonl", ts.Attempt{Schema: ts.Schema, JobID: e.Job.ID, Attempt: 1, Outcome: e.Outcome, ResponseID: e.ResponseID, Cost: e.Cost})
	out := filepath.Join(dir, "results.html")
	if err := Write(dir, out); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, out); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing output: %v", err)
	}
	if info, err := os.Stat(out); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		t.Fatalf("private output: %v, %v", info, err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	html := string(b)
	for _, want := range []string{"default-src 'none'", "sha256-" + hash(script), "sha256-" + hash(css), `"9007199254740993"`, `"18446744073709551615"`} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(html, "<img") || strings.Contains(html, "innerHTML") || strings.Count(html, "</script>") != 2 {
		t.Fatal("unsafe markup")
	}
	_, tail, _ := strings.Cut(html, `id="report">`)
	payload, _, _ := strings.Cut(tail, "</script>")
	var data struct {
		Metrics []metric   `json:"metrics"`
		Grades  []ts.Grade `json:"grades"`
	}
	if err := json.Unmarshal([]byte(payload), &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Metrics) != 2 || data.Metrics[0].KeyRevision != "a" || *data.Metrics[0].Mean != 0 || *data.Metrics[1].Mean != 1 || data.Grades[0].Reason != hostile {
		t.Fatal("lost literal text or combined distinct keys")
	}
}

func TestSelectedMetrics(t *testing.T) {
	dir := t.TempDir()
	m := plan(t, "a", "b", "c")
	s := ts.Selection{Revision: "rule", Keys: make(map[string][]ts.KeyIdentity)}
	var rows []ts.Evidence
	var grades []ts.Grade
	for i, job := range m.Jobs {
		o := ts.Outcome{Kind: ts.Accepted, Text: "answer"}
		id, err := ts.ResponseID(job.ID, 1, o)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, ts.Evidence{Schema: ts.Schema, Job: job, State: ts.Complete, Attempt: 1, ResponseID: id, Outcome: &o})
		scorer := "exact"
		if i == 2 {
			scorer = "casefold"
		}
		k := ts.KeyIdentity{Scorer: scorer, KeyRevision: job.CaseID, KeyDigest: "digest-" + job.CaseID}
		s.Keys[job.CaseID] = []ts.KeyIdentity{k}
		grades = append(grades, ts.Grade{Schema: ts.Schema, ResponseID: id, Revision: s.Revision, Scorer: scorer,
			KeyRevision: k.KeyRevision, KeyDigest: k.KeyDigest, Status: "graded", Score: new(float64(i))})
	}
	write(t, dir, "plan.json", m)
	write(t, dir, "evidence.jsonl", rows[0], rows[1], rows[2])
	write(t, dir, "grades.jsonl", grades[0], grades[1], grades[2])
	write(t, dir, "metadata.json", ts.Audit{ManifestID: m.ID, Selection: &s})
	summary := ts.Summarize(m, rows, grades)
	write(t, dir, "summary.json", summary)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	r, err := load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Metrics) != 2 || r.Metrics[0].Scorer != "casefold" || r.Metrics[0].Applicable != 1 || r.Metrics[0].Graded != 1 ||
		r.Metrics[1].Applicable != 2 || r.Metrics[1].KeyRevision != "" || *r.Metrics[1].Mean != 0.5 {
		t.Fatalf("unexpected selected metrics: %+v", r.Metrics)
	}
	reject := func(label string) {
		t.Helper()
		if _, err := load(root); err == nil {
			t.Fatalf("accepted %s", label)
		}
	}
	for label, edit := range map[string]func(*ts.Grade){
		"wrong key revision":  func(g *ts.Grade) { g.KeyRevision = "other" },
		"wrong digest":        func(g *ts.Grade) { g.KeyDigest = "other" },
		"wrong revision":      func(g *ts.Grade) { g.Revision = "other" },
		"inapplicable scorer": func(g *ts.Grade) { g.Scorer = "casefold" },
		"ungraded":            func(g *ts.Grade) { g.Status, g.Score = "ungraded", nil },
	} {
		g := grades[0]
		edit(&g)
		write(t, dir, "grades.jsonl", g, grades[1], grades[2])
		reject(label)
	}
	write(t, dir, "grades.jsonl", grades[0], grades[1])
	write(t, dir, "summary.json", ts.Summarize(m, rows, grades[:2]))
	reject("missing applicable grade with matching partial summary")
	write(t, dir, "grades.jsonl", grades[0], grades[1], grades[2])
	write(t, dir, "summary.json", summary)
	s.Keys["a"] = append(s.Keys["a"], s.Keys["a"][0])
	write(t, dir, "metadata.json", ts.Audit{ManifestID: m.ID, Selection: &s})
	reject("duplicate selected scorer")
	write(t, dir, "metadata.json", ts.Audit{ManifestID: m.ID})
	reject("summary without selected keys")
	s.Keys["a"] = s.Keys["a"][:1]
	write(t, dir, "metadata.json", ts.Audit{ManifestID: m.ID, Selection: &s})
	summary[0].Graded++
	write(t, dir, "summary.json", summary)
	reject("wrong summary")
	if err := os.Remove(filepath.Join(dir, "summary.json")); err != nil {
		t.Fatal(err)
	}
	reject("missing summary")
}

func TestAttemptLog(t *testing.T) {
	dir, e, _ := fixture(t)
	e.Attempt = 3
	e.Started = time.Unix(123, 0).UTC()
	e.Ended = e.Started.Add(time.Second)
	var err error
	e.ResponseID, err = ts.ResponseID(e.Job.ID, e.Attempt, *e.Outcome)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "grades.jsonl")
	write(t, dir, "evidence.jsonl", e)
	a := ts.Attempt{Schema: ts.Schema, JobID: e.Job.ID, Attempt: 1, Outcome: &ts.Outcome{Kind: ts.Limited}}
	b := a
	b.Attempt = 2
	c := ts.Attempt{Schema: ts.Schema, JobID: e.Job.ID, Attempt: 3, Started: e.Started, Ended: e.Ended, ResponseID: e.ResponseID, Outcome: e.Outcome,
		Resolved: e.Ended.Add(time.Hour), Resolution: &ts.Resolution{JobID: e.Job.ID, Attempt: 3, Cost: e.Cost}}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	write(t, dir, "attempts.jsonl", a, b, c)
	r, err := load(root)
	if err != nil {
		t.Fatal(err)
	}
	if r.Attempts[2].Cost != nil || *r.Attempts[2].Resolution.Cost != *e.Cost {
		t.Fatal("lost original or reconciled charge")
	}
	wrongCost, wrongResponse, wrongTime, wrongOutcome := c, c, c, c
	wrongCost.Resolution = new(*c.Resolution)
	wrongCost.Resolution.Cost = new(int64)
	wrongResponse.ResponseID = "wrong"
	wrongTime.Started = e.Ended
	wrongOutcome.Outcome = a.Outcome
	for label, attempts := range map[string][]any{
		"empty": {}, "gap": {a, c}, "duplicate": {a, b, b, c}, "missing latest": {a, b},
		"cost": {a, b, wrongCost}, "response": {a, b, wrongResponse}, "time": {a, b, wrongTime}, "outcome": {a, b, wrongOutcome},
	} {
		write(t, dir, "attempts.jsonl", attempts...)
		if _, err := load(root); err == nil {
			t.Errorf("accepted invalid attempt log: %s", label)
		}
	}
}

func TestInvalidExport(t *testing.T) {
	dir, e, g := fixture(t)
	out := filepath.Join(dir, "results.html")
	fail := func() {
		t.Helper()
		if Write(dir, out) == nil {
			t.Fatal("accepted invalid export")
		}
		if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("left output file: %v", err)
		}
	}
	write(t, dir, "grades.jsonl", g, g)
	fail()
	write(t, dir, "grades.jsonl")
	e.Outcome.Text = "different"
	write(t, dir, "evidence.jsonl", e)
	fail()
	write(t, dir, "evidence.jsonl", ts.Evidence{Schema: ts.Schema, Job: e.Job, State: ts.Pending})
	write(t, dir, "metadata.json", false)
	fail()
	if err := os.Remove(filepath.Join(dir, "metadata.json")); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, out); err != nil {
		t.Fatalf("pending export with no grades or optional files: %v", err)
	}
}

func TestRefuseSymlinks(t *testing.T) {
	dir, _, _ := fixture(t)
	path := filepath.Join(dir, "results.html")
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if err := Write(dir, path); err == nil {
		t.Fatal("accepted dangling output link")
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wrote through link")
	}
	if err := os.Symlink(filepath.Join(dir, "plan.json"), filepath.Join(dir, "metadata.json")); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, path+".new"); err == nil {
		t.Fatal("accepted linked metadata")
	}
}

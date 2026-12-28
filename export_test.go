package trialset_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/score"
)

type snapshotStore struct {
	ts.Store
	snapshot *offlineStore
	calls    int
	err      error
}

func (s *snapshotStore) Snapshot(context.Context, string) ([]ts.Evidence, []ts.Grade, error) {
	s.calls++
	return s.snapshot.rows, s.snapshot.grades, s.err
}

func checkExportRows[T any](t *testing.T, path string, rows []T) {
	t.Helper()
	var want []byte
	for _, row := range rows {
		line, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, line...)
		want = append(want, '\n')
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s = %s, %v; want %s", path, got, err, want)
	}
}

func TestExportUsesSnapshot(t *testing.T) {
	base, m, keys := offlineFixture(t, ts.Complete, ts.Pending, ts.Complete)
	run := func(rev string) []ts.Grade {
		grades, err := ts.Score(t.Context(), base, m, keys, rev, map[string]ts.Scorer{"exact": score.Exact})
		if err != nil || len(grades) != 2 {
			t.Fatalf("grades = %+v, %v", grades, err)
		}
		return grades
	}
	b, a := run("b"), run("a")
	// Separate reads see an empty store. Only the snapshot has both revisions.
	s := &snapshotStore{Store: &offlineStore{}, snapshot: base}
	dir := filepath.Join(t.TempDir(), "out")
	if err := ts.Export(t.Context(), s, m, dir, ""); err != nil || s.calls != 1 {
		t.Fatalf("snapshot calls = %d, export error = %v", s.calls, err)
	}
	checkExportRows(t, filepath.Join(dir, "evidence.jsonl"), base.rows)
	checkExportRows(t, filepath.Join(dir, "grades.jsonl"), []ts.Grade{a[0], b[0], a[1], b[1]})
	if runtime.GOOS != "windows" {
		for _, name := range []string{".", "plan.json", "evidence.jsonl", "grades.jsonl"} {
			if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("expected private export: %v, %v", info, err)
			}
		}
	}
	if err := ts.Export(t.Context(), s, m, dir, ""); !errors.Is(err, os.ErrExist) {
		t.Fatalf("overwrite %s: %v", dir, err)
	}
	s.err = errors.New("snapshot failed")
	if err := ts.Export(t.Context(), s, m, dir+"-failed", ""); !errors.Is(err, s.err) {
		t.Fatalf("snapshot error = %v", err)
	}
}

func TestExportFailureLeavesNoFiles(t *testing.T) {
	for name, fail := range map[string]func(*offlineStore){
		"duplicate":     func(s *offlineStore) { s.grades = append(s.grades, s.grades[0]) },
		"orphan":        func(s *offlineStore) { s.grades[0].ResponseID = "orphan" },
		"missing score": func(s *offlineStore) { s.grades[0].Score = nil },
	} {
		s, m, keys := offlineFixture(t, ts.Complete)
		if _, err := ts.Score(t.Context(), s, m, keys, "v1", map[string]ts.Scorer{"exact": score.Exact}); err != nil {
			t.Fatal(err)
		}
		fail(s)
		parent := t.TempDir()
		if err := ts.Export(t.Context(), s, m, filepath.Join(parent, "out"), ""); err == nil {
			t.Fatalf("export accepted %s", name)
		}
		if files, err := os.ReadDir(parent); err != nil || len(files) != 0 {
			t.Fatalf("%s left export files: %v, %v", name, files, err)
		}
	}
}

func TestOfflineOperationsRejectInconsistentEvidence(t *testing.T) {
	for name, edit := range map[string]func(*offlineStore){
		"count":          func(s *offlineStore) { s.rows = s.rows[:1] },
		"duplicate":      func(s *offlineStore) { s.rows[0] = s.rows[1] },
		"no outcome":     func(s *offlineStore) { s.rows[0].Outcome = nil },
		"not accepted":   func(s *offlineStore) { s.rows[0].Outcome.Kind = ts.Unknown },
		"changed text":   func(s *offlineStore) { s.rows[0].Outcome.Text = "changed" },
		"false response": func(s *offlineStore) { s.rows[1].ResponseID = s.rows[0].ResponseID },
		"invalid state":  func(s *offlineStore) { s.rows[1].State = "invalid" },
	} {
		t.Run(name, func(t *testing.T) {
			s, m, keys := offlineFixture(t, ts.Complete, ts.Pending)
			edit(s)
			if _, err := ts.Score(t.Context(), s, m, keys, "v1", map[string]ts.Scorer{"exact": score.Exact}); err == nil || len(s.grades) != 0 {
				t.Fatal("scored inconsistent evidence")
			}
			if err := ts.Export(t.Context(), s, m, filepath.Join(t.TempDir(), "out"), ""); err == nil {
				t.Fatal("exported inconsistent evidence")
			}
		})
	}
}

package trialset

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

type snapshotter interface {
	Snapshot(context.Context, string) ([]Evidence, []Grade, error)
}

type auditSnapshotter interface {
	AuditSnapshot(context.Context, string) ([]Evidence, []Grade, Audit, error)
}

func exportRecords(ctx context.Context, s Store, id string) ([]Evidence, []Grade, error) {
	if ss, ok := s.(snapshotter); ok {
		return ss.Snapshot(ctx, id)
	}
	rows, err := s.Evidence(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	grades, err := s.Grades(ctx, id)
	return rows, grades, err
}

// Export publishes plan.json, evidence.jsonl and grades.jsonl in a new private
// directory. Evidence includes every job. An empty revision selects all grades;
// a revision without matches produces an empty grades file. Publication uses a
// single same-parent directory rename, subject to the filesystem's guarantees.
// For stores without Snapshot, the coordinator must prevent concurrent writes
// while Export reads evidence and grades separately.
func Export(ctx context.Context, s Store, m Manifest, dir, revision string) error {
	return export(ctx, s, m, dir, revision, nil)
}

// ExportSelected requires complete coverage of the supplied keys and rule
// revision and writes their summary. It never publishes the reference texts.
func ExportSelected(ctx context.Context, s Store, m Manifest, dir, revision string, keys []Key) error {
	if len(keys) == 0 || revision == "" {
		return errors.New("selected export requires keys and a rule revision")
	}
	return export(ctx, s, m, dir, revision, keys)
}

func export(ctx context.Context, s Store, m Manifest, dir, revision string, keys []Key) error {
	if revision != "" && !validLabel(revision) {
		return errors.New("invalid scoring revision")
	}
	dir = filepath.Clean(dir)
	if _, err := os.Lstat(dir); err == nil {
		return &os.PathError{Op: "export", Path: dir, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := registerOffline(ctx, s, m); err != nil {
		return err
	}
	var rows []Evidence
	var grades []Grade
	var audit Audit
	var err error
	ss, audited := s.(auditSnapshotter)
	if audited {
		rows, grades, audit, err = ss.AuditSnapshot(ctx, m.ID)
	} else {
		rows, grades, err = exportRecords(ctx, s, m.ID)
	}
	if err != nil {
		return err
	}
	if err := validateEvidence(ctx, m, rows); err != nil {
		return err
	}
	if keys != nil {
		grades, err = SelectGrades(m, rows, grades, keys, revision)
		if err != nil {
			return err
		}
		rules, err := keyRules(m, keys)
		if err != nil {
			return err
		}
		audit.Selection = &Selection{Revision: revision, Keys: make(map[string][]KeyIdentity, len(rules))}
		for id, group := range rules {
			for _, rule := range group {
				audit.Selection.Keys[id] = append(audit.Selection.Keys[id], KeyIdentity{Scorer: rule.scorer, KeyRevision: rule.revision, KeyDigest: rule.digest})
			}
		}
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".trialset-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := writeExport(ctx, stage, "plan.json", []Manifest{m}); err != nil {
		return err
	}
	if err := writeExport(ctx, stage, "evidence.jsonl", rows); err != nil {
		return err
	}
	order := make(map[string]int)
	for i, e := range rows {
		if e.State == Complete {
			order[e.ResponseID] = i
		}
	}
	selected, err := exportGrades(grades, revision, order)
	if err != nil {
		return err
	}
	if err := writeExport(ctx, stage, "grades.jsonl", selected); err != nil {
		return err
	}
	if keys != nil {
		summary, err := SummarizeChecked(m, rows, grades)
		if err != nil {
			return err
		}
		if err := writeExport(ctx, stage, "summary.json", [][]Summary{summary}); err != nil {
			return err
		}
	}
	if audited {
		if err := writeAudit(ctx, audit, stage); err != nil {
			return err
		}
	} else if keys != nil {
		audit.Schema, audit.ManifestID = Schema, m.ID
		if err := writeExport(ctx, stage, "metadata.json", []Audit{audit}); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(stage, dir)
}

func exportGrades(grades []Grade, revision string, order map[string]int) ([]*Grade, error) {
	var selected []*Grade
	for i := range grades {
		g := &grades[i]
		if revision != "" && g.Revision != revision {
			continue
		}
		if _, ok := order[g.ResponseID]; !ok {
			return nil, fmt.Errorf("grade %d has no matching response", i)
		}
		if err := g.Validate(); err != nil {
			return nil, fmt.Errorf("invalid grade at index %d: %w", i, err)
		}
		selected = append(selected, g)
	}
	compare := func(a, b *Grade) int {
		return cmp.Or(cmp.Compare(order[a.ResponseID], order[b.ResponseID]),
			cmp.Compare(a.Scorer, b.Scorer), cmp.Compare(a.KeyRevision, b.KeyRevision), cmp.Compare(a.Revision, b.Revision))
	}
	slices.SortFunc(selected, compare)
	for i := 1; i < len(selected); i++ {
		if compare(selected[i-1], selected[i]) == 0 {
			return nil, fmt.Errorf("duplicate grade for response %q", selected[i].ResponseID)
		}
	}
	return selected, nil
}

// The encoder emits a newline after each top-level value. Keep only the
// current encoded row in memory and check buffered writes before publication.
func writeExport[T any](ctx context.Context, stage, name string, rows []T) (err error) {
	f, err := os.OpenFile(filepath.Join(stage, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	w := bufio.NewWriter(f)
	enc := jsontext.NewEncoder(w, json.Deterministic(true))
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := json.MarshalEncode(enc, row); err != nil {
			return fmt.Errorf("encode %s row %d: %w", name, i+1, err)
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return f.Sync()
}

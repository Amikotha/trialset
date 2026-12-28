package trialset

import (
	"context"
	"errors"
	"fmt"
)

// ValidateKeySet checks the manifest, key identities and case coverage without
// requiring scorer implementations. Use ValidateKeys before scoring.
func ValidateKeySet(m Manifest, keys []Key) error {
	if err := Validate(m); err != nil {
		return err
	}
	_, err := keyRules(m, keys)
	return err
}

// SelectGrades requires a complete manifest and exactly one graded decision
// for each response and expected key. Other scorers and revisions may coexist
// in history. Results follow manifest order, then scorer name.
func SelectGrades(m Manifest, rows []Evidence, grades []Grade, keys []Key, revision string) ([]Grade, error) {
	if !validLabel(revision) {
		return nil, errors.New("invalid scoring revision")
	}
	if err := Validate(m); err != nil {
		return nil, err
	}
	rules, err := keyRules(m, keys)
	if err != nil {
		return nil, err
	}
	if err := validateEvidence(context.Background(), m, rows); err != nil {
		return nil, err
	}
	order := make(map[string]int, len(rows))
	for i, e := range rows {
		if e.State != Complete || e.Outcome.Limit != "" {
			return nil, fmt.Errorf("incomplete job %q", e.Job.ID)
		}
		order[e.ResponseID] = i
	}
	// Use the same history validation (including duplicate detection) as Export.
	history, err := exportGrades(grades, revision, order)
	if err != nil {
		return nil, err
	}
	type decision struct{ response, scorer, keyRevision string }
	index := make(map[decision]*Grade, len(history))
	for _, g := range history {
		index[decision{g.ResponseID, g.Scorer, g.KeyRevision}] = g
	}
	selected := make([]Grade, 0, len(rows))
	for _, e := range rows {
		for _, rule := range rules[e.Job.CaseID] {
			g := index[decision{e.ResponseID, rule.scorer, rule.revision}]
			switch {
			case g == nil:
				return nil, fmt.Errorf("missing grade for job %q, scorer %q, key revision %q", e.Job.ID, rule.scorer, rule.revision)
			case g.KeyDigest != rule.digest:
				return nil, fmt.Errorf("key digest mismatch for job %q, scorer %q", e.Job.ID, rule.scorer)
			case g.Score == nil:
				return nil, fmt.Errorf("ungraded job %q, scorer %q", e.Job.ID, rule.scorer)
			}
			grade := *g
			grade.Score = new(*g.Score)
			selected = append(selected, grade)
		}
	}
	return selected, nil
}

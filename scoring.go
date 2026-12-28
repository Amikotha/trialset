package trialset

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"
)

const maxDecisions = 1_000_000

// Validate checks a grade's fields. The store verifies the response reference.
func (g Grade) Validate() error {
	switch {
	case g.Schema != Schema || g.ResponseID == "" || g.KeyDigest == "":
		return errors.New("invalid grade schema or missing response ID or key digest")
	case !validLabel(g.Scorer) || !validLabel(g.KeyRevision) || !validLabel(g.Revision):
		return errors.New("invalid scorer or revision")
	case !(g.Status == "graded" && g.Score != nil || g.Status == "ungraded" && g.Score == nil):
		return errors.New("invalid grade status or score")
	case g.Score != nil && (math.IsNaN(*g.Score) || math.IsInf(*g.Score, 0)):
		return errors.New("non-finite score")
	case !utf8.ValidString(g.ResponseID) || !utf8.ValidString(g.KeyDigest) ||
		!utf8.ValidString(g.Extracted) || !utf8.ValidString(g.Reason):
		return errors.New("invalid UTF-8 in grade")
	}
	return nil
}

// ValidateKeys checks the manifest, coverage and scorer availability without
// invoking any scorer. Each case needs at least one key and at most one per scorer.
// A full plan may require up to one million scoring decisions.
func ValidateKeys(m Manifest, keys []Key, scorers map[string]Scorer) error {
	if err := Validate(m); err != nil {
		return err
	}
	_, err := scoringRules(m, keys, scorers)
	return err
}

// Score grades saved responses in manifest order, then by scorer name. Supply
// keys for every case, including cases with no response yet. Missing responses
// have no grade. Scorer errors affect only that decision; cancellation aborts the batch.
// Change the key or rule revision to record a different decision.
func Score(ctx context.Context, s Store, m Manifest, keys []Key, revision string, scorers map[string]Scorer) ([]Grade, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validLabel(revision) {
		return nil, errors.New("invalid scoring revision")
	}
	rules, err := scoringRules(m, keys, scorers)
	if err != nil {
		return nil, err
	}
	if err := registerOffline(ctx, s, m); err != nil {
		return nil, err
	}
	rows, err := s.Evidence(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	if err := validateEvidence(ctx, m, rows); err != nil {
		return nil, err
	}
	grades := make([]Grade, 0, len(rows))
	for _, e := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.State != Complete {
			continue
		}
		for _, rule := range rules[e.Job.CaseID] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			grades = append(grades, rule.grade(ctx, e, revision))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(grades) > 0 {
		if err := saveScoring(ctx, s, m, revision, rules, grades); err != nil {
			return nil, fmt.Errorf("save grades: %w", err)
		}
	}
	return grades, nil
}

type scoringRule struct {
	scorer, revision, digest, reference string
	fn                                  Scorer
}

func (rule scoringRule) grade(ctx context.Context, e Evidence, revision string) Grade {
	g := Grade{
		Schema: Schema, ResponseID: e.ResponseID, Revision: revision,
		Scorer: rule.scorer, KeyRevision: rule.revision, KeyDigest: rule.digest,
		Status: "ungraded",
	}
	if e.Outcome.Limit != "" {
		g.Reason = "incomplete: " + e.Outcome.Limit
		return g
	}
	result, err := rule.fn(ctx, CloneEvidence(e), rule.reference)
	switch {
	case err != nil:
		// A callback's diagnostic may contain the private reference.
		g.Reason = "scorer_error"
	case math.IsNaN(result.Score), math.IsInf(result.Score, 0),
		!utf8.ValidString(result.Reason), !utf8.ValidString(result.Extracted):
		g.Reason = "invalid_result"
	default:
		g.Status, g.Score = "graded", &result.Score
		g.Extracted, g.Reason = result.Extracted, result.Reason
	}
	return g
}

func scoringRules(m Manifest, keys []Key, scorers map[string]Scorer) (map[string][]scoringRule, error) {
	rules, err := keyRules(m, keys)
	if err != nil {
		return nil, err
	}
	for _, c := range m.Cases {
		for i, rule := range rules[c.ID] {
			fn := scorers[rule.scorer]
			if fn == nil {
				return nil, fmt.Errorf("unavailable scorer %q for case %q", rule.scorer, c.ID)
			}
			rules[c.ID][i].fn = fn
		}
	}
	return rules, nil
}

// Selection needs the same key identities as scoring, without loading callbacks.
func keyRules(m Manifest, keys []Key) (map[string][]scoringRule, error) {
	// Every key applies once per profile and repeat, even if some jobs are
	// still pending. Divide before expanding so the bound cannot overflow.
	if len(m.Config.Profiles) == 0 || m.Config.Repeats < 1 || len(keys) > maxDecisions/len(m.Config.Profiles)/m.Config.Repeats {
		return nil, fmt.Errorf("plan must contain 1 to %d scoring decisions", maxDecisions)
	}
	if err := checkKeys(keys); err != nil {
		return nil, err
	}
	rules := make(map[string][]scoringRule, len(m.Cases))
	for _, c := range m.Cases {
		rules[c.ID] = nil
	}
	for _, k := range keys {
		if _, ok := rules[k.CaseID]; !ok {
			return nil, fmt.Errorf("key for unknown case %q", k.CaseID)
		}
		digest, err := planDigest(k)
		if err != nil {
			return nil, fmt.Errorf("encode key for case %q: %w", k.CaseID, err)
		}
		rules[k.CaseID] = append(rules[k.CaseID], scoringRule{
			scorer: k.Scorer, revision: k.Revision, digest: digest, reference: *k.Reference,
		})
	}
	for _, c := range m.Cases {
		if len(rules[c.ID]) == 0 {
			return nil, fmt.Errorf("missing key for case %q", c.ID)
		}
		slices.SortFunc(rules[c.ID], func(a, b scoringRule) int { return cmp.Compare(a.scorer, b.scorer) })
	}
	return rules, nil
}

func registerOffline(ctx context.Context, s Store, m Manifest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := Validate(m); err != nil {
		return err
	}
	return s.Register(ctx, m)
}

// Offline operations require one row per job, even for an untouched plan.
func validateEvidence(ctx context.Context, m Manifest, rows []Evidence) error {
	if len(rows) != len(m.Jobs) {
		return fmt.Errorf("got %d evidence rows for %d jobs", len(rows), len(m.Jobs))
	}
	cases := make(map[string]Case, len(m.Cases))
	for _, c := range m.Cases {
		cases[c.ID] = c
	}
	for i, e := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.Schema != Schema || e.Job != m.Jobs[i] {
			return fmt.Errorf("evidence mismatch for job %q", m.Jobs[i].ID)
		}
		if err := ValidateTrace(e, cases[e.Job.CaseID]); err != nil {
			return fmt.Errorf("invalid trace for job %q: %w", e.Job.ID, err)
		}
		switch e.State {
		case Complete:
			if e.Outcome == nil || e.Outcome.Kind != Accepted || e.ResponseID == "" {
				return fmt.Errorf("missing accepted response for job %q", e.Job.ID)
			}
			id, err := ResponseID(e.Job.ID, e.Attempt, *e.Outcome)
			if err != nil || id != e.ResponseID {
				return fmt.Errorf("response identity mismatch for job %q", e.Job.ID)
			}
		case Pending, Running, Blocked:
			if e.ResponseID != "" || (e.Outcome != nil && e.Outcome.Kind == Accepted) {
				return fmt.Errorf("unexpected response for job %q", e.Job.ID)
			}
		default:
			return fmt.Errorf("invalid state for job %q", e.Job.ID)
		}
	}
	return nil
}

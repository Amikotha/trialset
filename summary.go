package trialset

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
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

// Summary counts decisions per response and cases with at least one numeric
// score. Mean is nil without scored cases. StdErr is nil below two scored cases.
type Summary struct {
	ProfileID string   `json:"profile_id"`
	Scorer    string   `json:"scorer"`
	Graded    int      `json:"graded"`
	Ungraded  int      `json:"ungraded"`
	Cases     int      `json:"cases"`
	Mean      *float64 `json:"mean"`
	StdErr    *float64 `json:"stderr"`
}

// SummarizeChecked validates the manifest, evidence and a single grade selection
// before summarizing. Missing and ungraded decisions are allowed. Use SelectGrades
// first to require complete coverage against specific keys and a rule revision.
func SummarizeChecked(m Manifest, rows []Evidence, grades []Grade) ([]Summary, error) {
	if err := Validate(m); err != nil {
		return nil, err
	}
	if err := validateEvidence(context.Background(), m, rows); err != nil {
		return nil, err
	}
	responses := make(map[string]*Evidence, len(rows))
	for i := range rows {
		if rows[i].State == Complete {
			responses[rows[i].ResponseID] = &rows[i]
		}
	}
	type decision struct{ response, scorer string }
	type caseScorer struct{ caseID, scorer string }
	type keyIdentity struct{ revision, digest string }
	seen := make(map[decision]bool, len(grades))
	revisions := make(map[string]string)
	keys := make(map[caseScorer]keyIdentity)
	for i, g := range grades {
		if err := g.Validate(); err != nil {
			return nil, fmt.Errorf("invalid grade at index %d: %w", i, err)
		}
		e := responses[g.ResponseID]
		if e == nil {
			return nil, fmt.Errorf("grade %d has no matching response", i)
		}
		if e.Outcome.Limit != "" && g.Score != nil {
			return nil, fmt.Errorf("graded incomplete job %q", e.Job.ID)
		}
		d := decision{g.ResponseID, g.Scorer}
		if seen[d] {
			return nil, fmt.Errorf("duplicate grade for response %q, scorer %q", g.ResponseID, g.Scorer)
		}
		seen[d] = true
		if rev, ok := revisions[g.Scorer]; ok && rev != g.Revision {
			return nil, fmt.Errorf("mixed rule revisions for scorer %q", g.Scorer)
		}
		revisions[g.Scorer] = g.Revision
		pair := caseScorer{e.Job.CaseID, g.Scorer}
		key := keyIdentity{g.KeyRevision, g.KeyDigest}
		if prev, ok := keys[pair]; ok && prev != key {
			return nil, fmt.Errorf("inconsistent key revision or digest for case %q, scorer %q", e.Job.CaseID, g.Scorer)
		}
		keys[pair] = key
	}
	return Summarize(m, rows, grades), nil
}

// Summarize averages graded repeats within each case, then weights each case
// equally. It assumes a single selection: at most one decision per response and
// scorer, one rule revision per scorer and one key revision and digest per case
// and scorer. Use SummarizeChecked to validate these assumptions.
func Summarize(m Manifest, rows []Evidence, grades []Grade) []Summary {
	byResponse := make(map[string][]*Grade, len(rows))
	for i := range grades {
		g := &grades[i]
		byResponse[g.ResponseID] = append(byResponse[g.ResponseID], g)
	}
	type group struct {
		Summary
		repeats map[string][]float64
	}
	groups := make(map[string]map[string]*group)
	for _, e := range rows {
		if e.State != Complete {
			continue
		}
		profile, id := e.Job.ProfileID, e.Job.CaseID
		if groups[profile] == nil {
			groups[profile] = make(map[string]*group)
		}
		for _, g := range byResponse[e.ResponseID] {
			a := groups[profile][g.Scorer]
			if a == nil {
				a = &group{Summary: Summary{ProfileID: profile, Scorer: g.Scorer}, repeats: make(map[string][]float64)}
				groups[profile][g.Scorer] = a
			}
			if g.Score == nil {
				a.Ungraded++
				continue
			}
			a.Graded++
			a.repeats[id] = append(a.repeats[id], *g.Score)
		}
	}
	var out []Summary
	for _, p := range m.Config.Profiles {
		for _, scorer := range slices.Sorted(maps.Keys(groups[p.ID])) {
			a := groups[p.ID][scorer]
			a.Cases = len(a.repeats)
			means := make([]float64, 0, a.Cases)
			for _, id := range slices.Sorted(maps.Keys(a.repeats)) {
				mean, _ := sampleStats(a.repeats[id])
				means = append(means, mean)
			}
			if a.Cases > 0 {
				mean, stderr := sampleStats(means)
				a.Mean = &mean
				if a.Cases > 1 {
					a.StdErr = &stderr
				}
			}
			out = append(out, a.Summary)
		}
	}
	return out
}

// Scale before summing and squaring so even extreme finite scores remain
// representable. The standard error is the sample deviation divided by sqrt(n).
func sampleStats(values []float64) (float64, float64) {
	if len(values) == 1 {
		return values[0], 0
	}
	var scale, sum, squares float64
	for _, v := range values {
		scale = max(scale, math.Abs(v))
	}
	if scale == 0 {
		return 0, 0
	}
	for _, v := range values {
		sum += v / scale
	}
	n := float64(len(values))
	mean := sum / n
	for _, v := range values {
		d := v/scale - mean
		squares += d * d
	}
	return scale * mean, scale * math.Sqrt(squares/(n*(n-1)))
}

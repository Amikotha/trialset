package trialset_test

import (
	"reflect"
	"slices"
	"testing"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/score"
)

func TestSummarizeChecked(t *testing.T) {
	s, m, keys := offlineRepeats(t, 2, ts.Complete, ts.Complete)
	keys[1].Revision = "k2"
	grades, err := ts.Score(t.Context(), s, m, keys, "v1", score.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	grades[1].Score, grades[1].Status = nil, "ungraded"
	other := grades[0]
	other.Scorer, other.Revision = "other", "v2"
	grades = append(grades[:3], other)
	if got, err := ts.SummarizeChecked(m, s.rows, grades); err != nil || !reflect.DeepEqual(got, ts.Summarize(m, s.rows, grades)) {
		t.Fatalf("valid selection: %+v, %v", got, err)
	}
	for name, edit := range map[string]func([]ts.Grade){
		"duplicate": func(g []ts.Grade) { g[1].ResponseID = g[0].ResponseID },
		"rule":      func(g []ts.Grade) { g[2].Revision = "v2" },
		"key":       func(g []ts.Grade) { g[1].KeyRevision = "k2" },
		"digest":    func(g []ts.Grade) { g[1].KeyDigest = g[2].KeyDigest },
		"orphan":    func(g []ts.Grade) { g[1].ResponseID = "unknown" },
		"invalid":   func(g []ts.Grade) { g[1].Status = "graded" },
	} {
		bad := slices.Clone(grades)
		edit(bad)
		if got, err := ts.SummarizeChecked(m, s.rows, bad); err == nil || got != nil {
			t.Errorf("accepted %s", name)
		}
	}
	if _, err := ts.SummarizeChecked(m, s.rows[:3], grades); err == nil {
		t.Fatal("accepted missing evidence")
	}
}

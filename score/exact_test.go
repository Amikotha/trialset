package score_test

import (
	"testing"

	"github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/score"
)

func TestExact(t *testing.T) {
	for _, tc := range []struct {
		answer, reference string
		want              float64
	}{
		{" a\n", " a\n", 1}, {" a\n", "a", 0}, {"ab", "b", 0},
		{"A", "a", 0}, {"\u00e9", "e\u0301", 0}, {"", "", 1},
	} {
		e := trialset.Evidence{State: trialset.Complete, Outcome: &trialset.Outcome{Kind: trialset.Accepted, Text: tc.answer}}
		got, err := score.Exact(t.Context(), e, tc.reference)
		if err != nil || got.Score != tc.want {
			t.Errorf("Exact(%q, %q) = %+v, %v; want %v", tc.answer, tc.reference, got, err, tc.want)
		}
	}
}

func TestExactRequiresResponse(t *testing.T) {
	e := trialset.Evidence{State: trialset.Complete, Outcome: &trialset.Outcome{Kind: trialset.Unknown}}
	if _, err := score.Exact(t.Context(), e, ""); err == nil {
		t.Fatal("scored an unknown outcome as an empty answer")
	}
}

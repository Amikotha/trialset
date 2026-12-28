package score_test

import (
	"testing"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/score"
)

func TestBuiltins(t *testing.T) {
	scorers := score.Builtins()
	e := ts.Evidence{State: ts.Complete, Outcome: &ts.Outcome{Kind: ts.Accepted, Text: "Zürich"}}
	for _, tc := range []struct {
		name, ref string
		want      float64
	}{
		{"exact", "zürich", 0}, {"casefold", "zürich", 1}, {"casefold", "Zürich ", 0},
		{"contains", "üri", 1}, {"contains", "zü", 0}, {"nonempty", "", 1}, {"tool_sequence", "[]", 1},
	} {
		if got, err := scorers[tc.name](t.Context(), e, tc.ref); err != nil || got.Score != tc.want {
			t.Errorf("%s(%q) = %+v, %v", tc.name, tc.ref, got, err)
		}
	}
	e.Outcome.Text = " \t\n"
	if got, err := scorers["nonempty"](t.Context(), e, ""); err != nil || got.Score != 0 {
		t.Errorf("whitespace = %+v, %v", got, err)
	}
}

func TestToolSequence(t *testing.T) {
	e := ts.Evidence{
		State:   ts.Complete,
		Turns:   []ts.Turn{{Outcome: ts.Outcome{Kind: ts.Continued, ToolCalls: []ts.ToolCall{{Name: "a"}, {Name: "b"}}}}},
		Outcome: &ts.Outcome{Kind: ts.Accepted, ToolCalls: []ts.ToolCall{{Name: "a"}}},
	}
	for ref, want := range map[string]float64{`["a","b","a"]`: 1, `["a","a","b"]`: 0, `["a","b"]`: 0} {
		if got, err := score.ToolSequence(t.Context(), e, ref); err != nil || got.Score != want {
			t.Errorf("tool_sequence(%q) = %+v, %v", ref, got, err)
		}
	}
	for _, ref := range []string{`null`, `[null]`, `[""]`, `"a"`, `[1]`} {
		if _, err := score.ToolSequence(t.Context(), e, ref); err == nil {
			t.Errorf("accepted %q", ref)
		}
	}
}

package integration_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
	"github.com/shanthropic/trialset/score"
	"github.com/shanthropic/trialset/store/sqlite"
)

// One job crosses a restart, a tool round-trip, a recoverable throttle and an
// explicit submission. Only the throttled turn may be attempted twice.
func TestAgentResumeAndScore(t *testing.T) {
	ctx := t.Context()
	base := paidFixture(t)
	p := &base.Config.Profiles[0]
	p.LimitMode, p.Cap, p.TokenLimit = "usage", 16, 12 // less than one reservation, enough for three calls
	tools := ts.BuiltinTools()
	c := base.Cases[0]
	c.Tools = []ts.ToolSpec{tools["add"].Spec, tools["submit"].Spec}
	c.MaxTurns = 3
	m := must(ts.Plan(base.Config, []ts.Case{c}))
	path := filepath.Join(t.TempDir(), "ledger.db")
	db := must(sqlite.Create(path))
	var calls int
	provider := generate(func(_ context.Context, req ts.Request) ts.Outcome {
		calls++
		o := ts.Outcome{Kind: ts.Accepted, ServedModel: req.Model, Finish: "tool_calls", InputTokens: new(int64(2)), OutputTokens: new(int64(1))}
		switch calls {
		case 1:
			o.ToolCalls = []ts.ToolCall{{ID: "a", Name: "add", Arguments: `{"x":15,"y":27}`}}
		case 2, 3:
			if last := req.Messages[len(req.Messages)-1]; last.Role != "tool" || last.Content != "42" || last.ToolCallID != "a" {
				t.Errorf("tool reply: %+v", last)
			}
			if calls == 2 {
				return ts.Outcome{Kind: ts.Limited, RetryAfter: time.Millisecond}
			}
			o.Finish, o.Text = "stop", "intermediate"
		case 4:
			if len(req.Messages) != 5 {
				t.Errorf("history: %+v", req.Messages)
			}
			o.ToolCalls = []ts.ToolCall{{ID: "b", Name: "submit", Arguments: `{"answer":"42"}`}}
		default:
			t.Error("replayed generation")
		}
		return o
	})
	providers := map[string]ts.Provider{p.ID: provider}
	// Stop after executing the first tool and reopen the committed turn.
	firstCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	tool := tools["add"]
	call := tool.Call
	tool.Call = func(ctx context.Context, s string) (string, error) {
		text, err := call(ctx, s)
		cancel()
		return text, err
	}
	tools["add"] = tool
	if _, err := ts.Run(firstCtx, db, m, providers, ts.RunOptions{Tools: tools}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = must(sqlite.OpenExisting(path))
	defer db.Close()
	if e := must(db.Progress(ctx, m.Jobs[0].ID)); calls != 1 || len(e.Turns) != 1 || e.State != ts.Pending {
		t.Fatalf("checkpoint: %+v", e)
	}
	if r := must(ts.Run(ctx, db, m, providers, ts.RunOptions{Tools: tools})); r.Completed != 1 || calls != 4 || r.Balances[0].Settled != 12 || r.Balances[0].Tokens != 9 {
		t.Fatalf("resume: %+v calls %d", r, calls)
	}
	keys := []ts.Key{{CaseID: c.ID, Scorer: "exact", Revision: "1", Reference: new("42")}, {CaseID: c.ID, Scorer: "tool_sequence", Revision: "1", Reference: new(`["add","submit"]`)}}
	gs := must(ts.Score(ctx, db, m, keys, "1", score.Builtins()))
	if len(gs) != 2 || *gs[0].Score != 1 || *gs[1].Score != 1 {
		t.Fatal(gs)
	}
	out := filepath.Join(t.TempDir(), "selected")
	if err := ts.ExportSelected(ctx, db, m, out, "1", keys); err != nil {
		t.Fatal(err)
	}
	attempts := decodeRows[ts.Attempt](t, must(os.ReadFile(filepath.Join(out, "attempts.jsonl"))))
	if len(attempts) != 4 || attempts[3].ResponseID != gs[0].ResponseID {
		t.Fatal(attempts)
	}
}

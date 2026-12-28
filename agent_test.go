package trialset

import (
	"context"
	"errors"
	"testing"
)

func TestSubmitPreservesAssistantAndValidatesAnswer(t *testing.T) {
	cfg, cases := plannerInputs()
	tools := BuiltinTools()
	c := cases[0]
	c.Tools, c.MaxTurns = []ToolSpec{tools["submit"].Spec}, 2
	m := mustPlannerManifest(t, cfg, []Case{c})
	r := runner{cases: map[string]Case{c.ID: c}, RunOptions: RunOptions{Tools: tools}}
	p := cfg.Profiles[0]
	res := runResult{job: m.Jobs[0], queue: &runQueue{profile: p}, out: Outcome{
		Kind: Accepted, ServedModel: p.Model, Text: "original", Finish: "tool_calls",
		ToolCalls: []ToolCall{{ID: "a", Name: "submit", Arguments: `{"answer":""}`}},
	}}
	r.advance(t.Context(), &res)
	e := Evidence{Job: res.job, Attempt: 1, State: Complete, Outcome: &res.out}
	if err := ValidateTrace(e, c); err != nil || res.out.Text != "original" || res.out.Finish != "submit" || res.out.Submission == nil || *res.out.Submission != "" {
		t.Fatalf("submitted: %+v, %v", res.out, err)
	}
	ms := Transcript(c, e)[len(c.Messages):]
	if len(ms) != 2 || ms[0].Content != "original" || ms[1].Role != "tool" || ms[1].ToolCallID != "a" || ms[1].Content != "" {
		t.Fatalf("transcript: %+v", ms)
	}
	for name, change := range map[string]func(*Outcome){
		"different answer": func(o *Outcome) { *o.Submission = "other" },
		"extra argument":   func(o *Outcome) { o.ToolCalls[0].Arguments = `{"answer":"","extra":""}` },
		"missing ID":       func(o *Outcome) { o.ToolCalls[0].ID = "" },
		"refusal":          func(o *Outcome) { o.Refusal = "no" },
		"plain answer":     func(o *Outcome) { o.Finish, o.ToolCalls, o.Submission = "stop", nil, nil },
	} {
		bad := CloneEvidence(e)
		change(bad.Outcome)
		if ValidateTrace(bad, c) == nil || ValidateTrace(e, c) != nil {
			t.Errorf("failed to isolate or reject %s", name)
		}
	}
	res.out = Outcome{Kind: Accepted, ServedModel: p.Model, Finish: "stop", Refusal: "no"}
	r.advance(t.Context(), &res)
	if res.out.Kind != Accepted || res.out.Limit == "" {
		t.Fatalf("refused submission: %+v", res.out)
	}
	c.FollowUps = []string{"again"}
	if _, err := Plan(cfg, []Case{c}); err == nil {
		t.Error("accepted submit with follow_ups")
	}
	c.FollowUps, c.Agent, c.AgentRevision = nil, "custom", "1"
	if _, err := Plan(cfg, []Case{c}); err == nil {
		t.Error("accepted submit with agent")
	}
}

func TestInterruptedCallbacksPreserveOutcome(t *testing.T) {
	for _, kind := range []string{"agent", "tool", "submit", "tool error"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := Case{MaxTurns: 2}
			res := runResult{queue: &runQueue{}, job: Job{TurnLimit: 2}, out: Outcome{Kind: Accepted, Finish: "stop", Text: "original"}}
			r := runner{RunOptions: RunOptions{Tools: BuiltinTools()}}
			want := "tool_interrupted"
			if kind == "agent" {
				c.Agent, want = "a", "agent_interrupted"
				r.Agents = map[string]Agent{"a": {Next: func(context.Context, AgentState) (string, error) {
					cancel()
					return "next", nil
				}}}
			} else {
				name := "add"
				if kind == "submit" {
					name = "submit"
				}
				tool := r.Tools[name]
				tool.Call = func(context.Context, string) (string, error) {
					if kind == "tool error" {
						return "private", errors.New("private")
					}
					cancel()
					return "", ctx.Err()
				}
				r.Tools[name] = tool
				c.Tools = []ToolSpec{tool.Spec}
				res.out.Finish = "tool_calls"
				res.out.ToolCalls = []ToolCall{{ID: "a", Name: name, Arguments: `{}`}}
			}
			r.cases = map[string]Case{"": c}
			r.advance(ctx, &res)
			o := res.out
			if kind == "tool error" {
				if o.Kind != Continued || o.Next == nil || len(o.Next.Messages) != 1 || o.Next.Messages[0].Content != "Tool error: check arguments and try again." {
					t.Fatalf("tool error: %+v", o)
				}
				o.Next.Messages[0].ToolCallID = "b"
				if validContinuation(c, o, 0) {
					t.Error("resumed with mismatched call ID")
				}
			} else if o.Kind != Accepted || o.Limit != want || o.Text != "original" || o.Next != nil {
				t.Fatalf("interrupted: %+v", o)
			}
		})
	}
}

func TestScriptTransitionsAndRetryBounds(t *testing.T) {
	c := Case{FollowUps: []string{"again"}}
	r := runner{cases: map[string]Case{"": c}}
	res := runResult{queue: &runQueue{}, job: Job{TurnLimit: 2}, out: Outcome{Kind: Accepted, Finish: "stop"}}
	r.advance(t.Context(), &res)
	e := Evidence{Job: res.job, State: Pending, Attempt: 1, Turns: []Turn{{Attempt: 1, Outcome: res.out}}}
	e.Outcome = &e.Turns[0].Outcome
	if err := ValidateTrace(e, c); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Outcome){
		"wrong prompt": func(o *Outcome) { o.Next.Messages[0].Content = "different" },
		"truncated":    func(o *Outcome) { o.Finish = "length" },
		"refusal":      func(o *Outcome) { o.Refusal = "no" },
		"limit":        func(o *Outcome) { o.Limit = "turns" },
	} {
		bad := CloneEvidence(e)
		bad.Outcome = &bad.Turns[0].Outcome
		change(bad.Outcome)
		if ValidateTrace(bad, c) == nil {
			t.Errorf("resumed %s", name)
		}
	}
	e.Outcome, e.Attempt = &Outcome{Kind: Limited}, 1+MaxAttempts
	if ValidateTrace(e, c) == nil {
		t.Error("resumed exhausted retries")
	}
	res.out = Outcome{Kind: Accepted, Finish: "length"}
	r.advance(t.Context(), &res)
	if res.out.Kind != Accepted || res.out.Limit == "" {
		t.Fatalf("incomplete script: %+v", res.out)
	}
}

func TestSampleLimitsUseOnlyRequiredCounters(t *testing.T) {
	o := Outcome{TotalTokens: new(int64(3))}
	if got := sampleLimit(Case{TokenLimit: 6}, Profile{Protocol: Chat}, []Turn{{Outcome: o}}, o); got != "tokens" {
		t.Errorf("combined totals: %q", got)
	}
	if got := sampleLimit(Case{CostLimit: 1}, Profile{Protocol: Echo}, nil, Outcome{}); got != "" {
		t.Errorf("free echo: %q", got)
	}
	if got := sampleLimit(Case{CostLimit: 1}, Profile{Protocol: Chat}, nil, o); got != "unmetered" {
		t.Errorf("missing price split: %q", got)
	}
}

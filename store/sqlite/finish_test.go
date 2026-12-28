package sqlite

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
)

func TestNotSentReleasesOnlyBudget(t *testing.T) {
	p := profile()
	p.RPM, p.TPM = 1, 10
	f := setup(t, p)
	for n := 1; n <= ts.MaxAttempts; n++ {
		offset := time.Duration(n-1) * time.Minute
		f.claim(0, offset, n, "")
		out := ts.Outcome{Kind: ts.NotSent, Code: "canceled", RetryAfter: time.Hour}
		check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, n, out, epoch.Add(offset)))
		f.reopen()
		f.balance(0, 0, false)
		f.claim(1, offset, 0, "rpm")
		want := ts.Pending
		if n == ts.MaxAttempts {
			want = ts.Blocked
		}
		e := f.evidence(0)
		if e.State != want || e.Attempt != n || e.Outcome.Kind != ts.NotSent || e.Cost == nil || *e.Cost != 0 || e.ResponseID != "" {
			t.Fatal(e)
		}
	}
	f.claim(0, ts.MaxAttempts*time.Minute, 0, "blocked")
	f.claim(1, ts.MaxAttempts*time.Minute, 1, "")
}

func TestHeldUsageChecksOverrun(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		name                 string
		kind                 ts.Kind
		input, output, total *int64
		paused               bool
	}{
		{"quarantined at reserve", ts.Quarantined, n(6), n(4), nil, false},
		{"total only at reserve", ts.Accepted, nil, nil, n(12), false},
		{"total only over reserve", ts.Accepted, nil, nil, n(13), true},
		{"total overflow", ts.Quarantined, nil, nil, n(math.MaxInt64), true},
		{"infer output", ts.Accepted, n(5), nil, n(10), true},
		{"infer input", ts.Quarantined, nil, n(5), n(10), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, profile())
			f.claim(0, 0, 1, "")
			out := answer()
			out.Kind, out.InputTokens, out.OutputTokens, out.TotalTokens = tc.kind, tc.input, tc.output, tc.total
			check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, out, epoch))
			f.balance(25, 0, tc.paused)
			want := ts.Blocked
			if tc.kind == ts.Accepted {
				want = ts.Complete
			}
			e := f.evidence(0)
			if e.State != want || e.Cost != nil || !reflect.DeepEqual(e.Outcome, &out) {
				t.Fatal(e)
			}
		})
	}
}

func TestUsageConsistency(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	for _, tc := range []struct{ input, output, total *int64 }{
		{n(-1), n(1), nil}, {nil, nil, n(-1)}, {n(3), nil, n(2)}, {n(1), n(2), n(4)},
	} {
		f := setup(t, profile())
		f.claim(0, 0, 1, "")
		out := answer()
		out.InputTokens, out.OutputTokens, out.TotalTokens = tc.input, tc.output, tc.total
		check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, out, epoch))
		f.balance(25, 0, true)
		e := f.evidence(0)
		if e.State != ts.Blocked || e.Outcome.Kind != ts.Quarantined || e.Outcome.Code != "invalid_usage" || e.Cost != nil || e.ResponseID != "" {
			t.Fatal(e)
		}
	}
}

func TestNonGenerationWithUsage(t *testing.T) {
	for _, out := range []ts.Outcome{
		{Kind: ts.Limited, InputTokens: new(int64(1))},
		{Kind: ts.NotSent, OutputTokens: new(int64(1))},
		{Kind: ts.Rejected, TotalTokens: new(int64(1))},
		{Kind: ts.Limited, Text: "already generated"},
		{Kind: ts.Quarantined, Code: "invalid_provider_state"},
	} {
		f := setup(t, profile())
		f.claim(0, 0, 1, "")
		job := f.m.Jobs[0].ID
		check(t, f.Finish(f.ctx, job, 1, out, epoch))
		f.balance(25, 0, false)
		if e := f.evidence(0); e.State != ts.Blocked || e.Cost != nil || e.Outcome.Kind != ts.Quarantined {
			t.Fatal(e)
		}
		if f.Resolve(f.ctx, ts.Resolution{JobID: job, Attempt: 1, Cost: new(int64), NoGeneration: true, Reason: "review", Evidence: "log"}) == nil {
			t.Fatal("discarded response evidence", out.Kind)
		}
	}
}

func TestCorrectInvalidUsage(t *testing.T) {
	p := profile()
	p.TokenLimit = 100
	for _, out := range []ts.Outcome{
		{Kind: ts.Quarantined, InputTokens: new(int64(math.MaxInt64)), OutputTokens: new(int64(1))},
		{Kind: ts.Quarantined, InputTokens: new(int64(8)), OutputTokens: new(int64(3)), TotalTokens: new(int64(4))},
		{Kind: ts.Quarantined, TotalTokens: new(int64(math.MaxInt64))},
	} {
		f := setup(t, p)
		f.claim(0, 0, 1, "")
		check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, answer(), epoch))
		f.claim(1, 0, 1, "")
		job := f.m.Jobs[1].ID
		check(t, f.Finish(f.ctx, job, 1, out, epoch))
		r := ts.Resolution{JobID: job, Attempt: 1, Cost: new(int64(5)), Reason: "corrected usage", Evidence: "statement"}
		for _, n := range []*int64{nil, new(int64), new(int64(math.MaxInt64))} {
			r.Tokens = n
			if f.Resolve(f.ctx, r) == nil {
				t.Fatal("allowed missing, zero or overflowing correction")
			}
		}
		r.Tokens, r.NoGeneration = nil, true
		if f.Resolve(f.ctx, r) == nil {
			t.Fatal("discarded conflicting positive counters")
		}
		r.Tokens, r.NoGeneration = new(int64(2)), false
		check(t, f.Resolve(f.ctx, r))
		f.balance(0, 10, true)
		balances, err := f.Balances(f.ctx)
		check(t, err)
		if balances[0].Tokens != 4 {
			t.Fatal("incorrect token balance", balances)
		}
		_, _, audit, err := f.AuditSnapshot(f.ctx, f.m.ID)
		check(t, err)
		a := audit.Attempts[1]
		if out.InputTokens != nil {
			out.Code = "invalid_usage"
		}
		if a.ActualTokens != nil || !reflect.DeepEqual(a.Resolution, &r) || !reflect.DeepEqual(a.Outcome, &out) {
			t.Fatal("lost reported or corrected usage", a)
		}
	}
}

func TestFinishPreservesStage(t *testing.T) {
	f := setup(t, profile())
	f.claim(0, 0, 1, "")
	job, out := f.m.Jobs[0].ID, answer()
	out.RequestID, out.Finish = "req", "tool_calls"
	out.ToolCalls = []ts.ToolCall{{ID: "call", Name: "submit", Arguments: `{"answer":"done"}`}}
	check(t, f.Stage(f.ctx, job, 1, out))
	out.Finish, out.Submission = "submit", new("done")
	for _, change := range []func(*ts.Outcome){
		func(o *ts.Outcome) { o.Text += " " }, func(o *ts.Outcome) { o.Refusal = "no" },
		func(o *ts.Outcome) { o.InputTokens = new(int64(1)) }, func(o *ts.Outcome) { o.OutputTokens = nil },
		func(o *ts.Outcome) { o.TotalTokens = new(int64(2)) }, func(o *ts.Outcome) { o.ServedModel = "other" },
		func(o *ts.Outcome) { o.ToolCalls[0].ID = "changed" }, func(o *ts.Outcome) { o.RequestID = "" },
		func(o *ts.Outcome) { o.TraceDigest = "changed" }, func(o *ts.Outcome) { o.Submission = new("other") },
		func(o *ts.Outcome) { o.RetryAfter = time.Second }, func(o *ts.Outcome) { o.Limit = "turns" },
	} {
		bad := ts.CloneEvidence(ts.Evidence{Outcome: &out}).Outcome
		change(bad)
		if f.Finish(f.ctx, job, 1, *bad, epoch) == nil {
			t.Fatal("changed staged response", bad)
		}
	}
	check(t, f.Finish(f.ctx, job, 1, out, epoch))
	f.balance(0, 5, false)
}

func TestEchoResolutionOnlyZero(t *testing.T) {
	p := profile()
	p.Protocol, p.EndpointHash, p.ServedModel = ts.Echo, "", ""
	p.InputPrice, p.OutputPrice, p.Fee, p.Cap = 0, 0, 0, 0
	f := setup(t, p)
	cfg, cases := f.m.Config, f.m.Cases
	cfg.Revision, cases[1].TokenLimit = "2", 10
	m, err := ts.Plan(cfg, cases)
	check(t, err)
	check(t, f.Register(f.ctx, m))
	f.m = m
	f.claim(0, 0, 1, "")
	f.claim(1, 0, 1, "")
	f.reopen()
	r := ts.Resolution{JobID: f.m.Jobs[0].ID, Attempt: 1, Cost: new(int64(1)), Reason: "local", Evidence: "log"}
	if f.Resolve(f.ctx, r) == nil {
		t.Fatal("charged an echo attempt")
	}
	r.Cost = new(int64)
	check(t, f.Resolve(f.ctx, r))
	r.JobID = f.m.Jobs[1].ID
	if f.Resolve(f.ctx, r) == nil {
		t.Fatal("missing token count under case token limit")
	}
	r.Tokens = new(int64(1))
	check(t, f.Resolve(f.ctx, r))
	f.balance(0, 0, false)
}

func TestRejectionPausesOnlyStoredProfile(t *testing.T) {
	p := profile()
	f := setup(t, p)
	f.claim(0, 0, 1, "")
	check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, ts.Outcome{Kind: ts.Rejected}, epoch))
	f.reopen()
	// Independent experiments can reuse a profile label. Only identical
	// stored profiles share the rejection, including across experiments.
	for _, experiment := range []string{"same", "different endpoint", "different account"} {
		q := p
		switch experiment {
		case "different endpoint":
			q.EndpointHash = strings.Repeat("b", 64)
		case "different account":
			q.Account = "other"
		}
		cfg := f.m.Config
		cfg.Experiment, cfg.Profiles = experiment, []ts.Profile{q}
		m, err := ts.Plan(cfg, f.m.Cases)
		check(t, err)
		check(t, f.Register(f.ctx, m))
		f.m = m
		if experiment == "same" {
			f.claim(0, 0, 0, "profile paused")
		} else {
			f.claim(0, 0, 1, "")
		}
	}
}

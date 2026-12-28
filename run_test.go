package trialset

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
)

type runProvider func(context.Context, Request) Outcome

func (f runProvider) Generate(ctx context.Context, req Request) Outcome { return f(ctx, req) }

func runPlan(t *testing.T, repeats int, pools ...string) Manifest {
	t.Helper()
	cfg := Config{Schema: Schema, Experiment: "run", Revision: "v1", Repeats: repeats}
	for i, pool := range pools {
		id := string(rune('a' + i))
		cfg.Profiles = append(cfg.Profiles, Profile{
			ID: id, Revision: "v1", Protocol: Echo, Model: id, Pool: pool,
			Account: "shared", Currency: "USD", InputBound: 50, MaxOutput: 50,
			Concurrency: 1, RPM: 60, TPM: 6000,
		})
	}
	m, err := Plan(cfg, []Case{{ID: "case0", Messages: []Message{{Role: "user", Content: "case0"}}}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func runProviders(m Manifest, f runProvider) map[string]Provider {
	p := make(map[string]Provider)
	for _, profile := range m.Config.Profiles {
		p[profile.ID] = f
	}
	return p
}

func runAnswer(_ context.Context, req Request) Outcome {
	return Outcome{Kind: Accepted, Text: req.Messages[0].Content, ServedModel: req.Model, Finish: "stop"}
}

// Only the coordinator accesses this store. A second Run sees all the rows
// from the first, including failed commits left in Running.
type runStore struct {
	Store
	rows         []Evidence
	byID         map[string]*Evidence
	starts       []time.Time
	outcomes     []Outcome
	gate         func(Job, time.Time) Claim
	firstSaveErr error
}

func (s *runStore) Register(ctx context.Context, m Manifest) error {
	if s.rows == nil {
		s.rows = make([]Evidence, len(m.Jobs))
		s.byID = make(map[string]*Evidence)
		for i, j := range m.Jobs {
			s.rows[i] = Evidence{Job: j, State: Pending}
			s.byID[j.ID] = &s.rows[i]
		}
	}
	return ctx.Err()
}

func (s *runStore) Evidence(ctx context.Context, _ string) ([]Evidence, error) {
	return s.rows, ctx.Err()
}

func (s *runStore) Balances(ctx context.Context) ([]Balance, error) { return nil, ctx.Err() }

func (s *runStore) Claim(ctx context.Context, _, id string, now time.Time) (Claim, error) {
	if err := ctx.Err(); err != nil {
		return Claim{}, err
	}
	e := s.byID[id]
	if e.State != Pending || e.Attempt >= MaxAttempts {
		return Claim{}, errors.New("unsafe claim")
	}
	if s.gate != nil {
		if c := s.gate(e.Job, now); c != (Claim{}) {
			return c, nil
		}
	}
	s.starts = append(s.starts, now)
	e.Started, e.State = now, Running
	e.Attempt++
	return Claim{Attempt: e.Attempt}, nil
}

func (s *runStore) Finish(ctx context.Context, id string, attempt int, out Outcome, _ time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e := s.byID[id]
	if e.State != Running || e.Attempt != attempt {
		return errors.New("unexpected finish")
	}
	s.outcomes = append(s.outcomes, out)
	if len(s.outcomes) == 1 && s.firstSaveErr != nil {
		return s.firstSaveErr
	}
	e.Outcome = &out
	e.State = Blocked
	if out.Kind == Accepted {
		e.State, e.Cost = Complete, new(int64)
	} else if (out.Kind == Limited || out.Kind == NotSent) && attempt < MaxAttempts {
		e.State = Pending
	}
	return nil
}

func TestRunResumesPoolAndProfileRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := runPlan(t, 2, "one", "one", "two", "two")
		s := new(runStore)
		p := runProviders(m, runAnswer)
		// Stop after the first start, with work left for every profile.
		s.gate = func(_ Job, now time.Time) Claim {
			if len(s.starts) > 0 {
				return Claim{Reason: "cooldown", Until: now.Add(time.Minute)}
			}
			return Claim{}
		}
		if r, err := Run(t.Context(), s, m, p, RunOptions{}); err != nil || r.Completed != 1 {
			t.Fatalf("first run: %+v, err %v", r, err)
		}
		s.gate = nil
		r, err := Run(t.Context(), s, m, p, RunOptions{})
		var order string
		for _, out := range s.outcomes {
			order += out.ServedModel
		}
		if err != nil || r.Completed != 8 || order != "acbdacbd" {
			t.Fatalf("dispatch order %s, report %+v, err %v", order, r, err)
		}
	})
}

func TestRunUsesIdleWorkerWhileAnotherPoolIsBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := runPlan(t, 2, "slow", "fast", "fast")
		m.Config.Profiles[1].Concurrency = 2
		m.Config.Profiles[2].Concurrency = 2
		m, err := Plan(m.Config, m.Cases)
		if err != nil {
			t.Fatal(err)
		}
		s := new(runStore)
		start := time.Now()
		p := runProviders(m, func(ctx context.Context, req Request) Outcome {
			if req.Model == "a" {
				time.Sleep(10 * time.Second)
			} else {
				time.Sleep(3 * time.Second)
			}
			return runAnswer(ctx, req)
		})
		r, err := Run(t.Context(), s, m, p, RunOptions{Workers: 4})
		if err != nil || r.Completed != 6 {
			t.Fatalf("report %+v, err %v", r, err)
		}
		// Fast profiles share two slots and one start per second. The slow
		// pool has one slot, so its second job waits until the first finishes.
		for i, seconds := range []time.Duration{0, 0, 1, 3, 4, 10} {
			if got := s.starts[i].Sub(start); got != seconds*time.Second {
				t.Errorf("start %d at %v, want %ds", i, got, seconds)
			}
		}
	})
}

func TestRunDeniedClaimDoesNotConsumePacingOrBlockPeers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := runPlan(t, 1, "one", "one", "two")
		for _, reason := range []string{"budget", "concurrency"} {
			s := new(runStore)
			s.gate = func(j Job, _ time.Time) Claim {
				if j.ProfileID == "a" && len(s.outcomes) == 0 {
					return Claim{Reason: reason}
				}
				if j.ProfileID == "c" {
					return Claim{Reason: "account paused"}
				}
				return Claim{}
			}
			start := time.Now()
			r, err := Run(t.Context(), s, m, runProviders(m, runAnswer), RunOptions{Workers: 2})
			if err != nil || r.Completed != 2 || r.Pending != 1 || r.Missing[0].Reason != "account paused" {
				t.Fatalf("%s: report %+v, err %v", reason, r, err)
			}
			if !s.starts[0].Equal(start) || time.Since(start) != time.Second || s.outcomes[0].ServedModel != "b" {
				t.Fatalf("%s: starts %v, outcomes %+v", reason, s.starts, s.outcomes)
			}
		}
	})
}

func TestRunLimitedResumesWithDurableCooldownAndAttemptCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := runPlan(t, 1, "one")
		s := new(runStore)
		start := time.Now()
		calls := 0
		p := runProviders(m, func(context.Context, Request) Outcome {
			calls++
			if calls == 1 {
				return Outcome{Kind: Limited, RetryAfter: 90 * time.Second}
			}
			return Outcome{Kind: Limited}
		})
		r, err := Run(t.Context(), s, m, p, RunOptions{})
		if err != nil || r.Pending != 1 || calls != 1 || time.Since(start) != 0 || s.outcomes[0].RetryAfter != 90*time.Second {
			t.Fatalf("first run: %+v, err %v, starts %v", r, err, s.starts)
		}
		// A fresh in-memory limiter starts full. Only the store remembers
		// the first run's cooldown.
		until := start.Add(90 * time.Second)
		s.gate = func(_ Job, now time.Time) Claim {
			if now.Before(until) {
				return Claim{Reason: "cooldown", Until: until}
			}
			return Claim{}
		}
		r, err = Run(t.Context(), s, m, p, RunOptions{MaxWait: 90 * time.Second})
		if err != nil || r.Blocked != 1 || calls != MaxAttempts || !s.starts[1].Equal(until) {
			t.Fatalf("resume: %+v, err %v, starts %v", r, err, s.starts)
		}
		backoff := s.outcomes[1].RetryAfter
		if backoff < 2*time.Second || backoff >= 3*time.Second || s.starts[2].Sub(until) != backoff {
			t.Fatalf("backoff %v, starts %v", backoff, s.starts)
		}
	})
}

func TestRunDoesNotReplayUncertainOrTerminalOutcomes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := runPlan(t, 1, "a", "b", "c", "d")
		s := new(runStore)
		p := runProviders(m, func(ctx context.Context, req Request) Outcome {
			switch req.Model {
			case "a":
				<-ctx.Done()
				return Outcome{Kind: Unknown, Code: "timeout"}
			case "b":
				return Outcome{Kind: Quarantined}
			case "c":
				return Outcome{Kind: Rejected}
			}
			return runAnswer(ctx, req)
		})
		start := time.Now()
		for range 2 {
			r, err := Run(t.Context(), s, m, p, RunOptions{})
			if err != nil || r.Blocked != 3 || r.Completed != 1 || len(s.starts) != 4 || time.Since(start) != time.Minute {
				t.Fatalf("report %+v, err %v, starts %v", r, err, s.starts)
			}
		}
	})
}

func TestRunCancellationSavesReturnedAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m := runPlan(t, 2, "one")
		s := new(runStore)
		p := runProviders(m, func(call context.Context, req Request) Outcome {
			cancel()
			<-call.Done()
			return runAnswer(call, req)
		})
		r, err := Run(ctx, s, m, p, RunOptions{})
		if !errors.Is(err, context.Canceled) || r.Completed != 1 || r.Pending != 1 || len(s.starts) != 1 {
			t.Fatalf("report %+v, err %v, starts %v", r, err, s.starts)
		}
	})
}

func TestRunCanceledAfterClaimBeforeInvocation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := runPlan(t, 1, "one")
	s := &runStore{gate: func(Job, time.Time) Claim {
		cancel()
		return Claim{} // Claim succeeds despite concurrent cancellation.
	}}
	p := runProviders(m, func(ctx context.Context, req Request) Outcome {
		t.Error("provider invoked after cancellation")
		return runAnswer(ctx, req)
	})
	r, err := Run(ctx, s, m, p, RunOptions{})
	if !errors.Is(err, context.Canceled) || r.Pending != 1 || len(s.outcomes) != 1 || !reflect.DeepEqual(s.outcomes[0], Outcome{Kind: NotSent, Code: "canceled"}) {
		t.Fatalf("report %+v, err %v, outcomes %+v", r, err, s.outcomes)
	}
	s.gate = nil
	r, err = Run(t.Context(), s, m, runProviders(m, runAnswer), RunOptions{})
	if err != nil || r.Completed != 1 || len(s.starts) != 2 {
		t.Fatalf("resume: report %+v, err %v, starts %v", r, err, s.starts)
	}
}

func TestRunDeadlineDuringQuotaWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		m := runPlan(t, 2, "one")
		s := &runStore{gate: func(_ Job, now time.Time) Claim {
			return Claim{Reason: "token window", Until: now.Add(20 * time.Second)}
		}}
		start := time.Now()
		r, err := Run(ctx, s, m, runProviders(m, runAnswer), RunOptions{})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 5*time.Second || r.Pending != 2 || len(s.starts) != 0 {
			t.Fatalf("report %+v, err %v, starts %v", r, err, s.starts)
		}
	})
}

func TestRunStorageFailureStopsDispatchAndDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := runPlan(t, 1, "one", "two", "three")
		fault := errors.New("write failed")
		s := &runStore{firstSaveErr: fault}
		ready := make(chan struct{})
		p := runProviders(m, func(ctx context.Context, req Request) Outcome {
			if req.Model == "a" {
				<-ready
				return runAnswer(ctx, req)
			}
			close(ready)
			<-ctx.Done()
			return Outcome{Kind: Unknown}
		})
		start := time.Now()
		r, err := Run(t.Context(), s, m, p, RunOptions{Workers: 2})
		if !errors.Is(err, fault) || r.Running != 1 || r.Blocked != 1 || r.Pending != 1 || len(s.outcomes) != 2 || time.Since(start) != 0 {
			t.Fatalf("report %+v, err %v, outcomes %+v", r, err, s.outcomes)
		}
	})
}

type boundRunProvider struct {
	runProvider
	profile Profile
}

func (p boundRunProvider) CheckProfile(profile Profile) error {
	if profile != p.profile {
		return errors.New("profile mismatch")
	}
	return nil
}

func TestRunChecksProvidersBeforeRegistration(t *testing.T) {
	m := runPlan(t, 1, "one", "two")
	m.Config.Profiles[1].Model = m.Config.Profiles[0].Model
	m, err := Plan(m.Config, m.Cases)
	if err != nil {
		t.Fatal(err)
	}
	s := new(runStore)
	a := boundRunProvider{runAnswer, m.Profile("a")}
	b := boundRunProvider{runAnswer, m.Profile("b")}
	for _, p := range []map[string]Provider{
		{"a": a},
		{"a": (*boundRunProvider)(nil), "b": b},
		{"a": runProvider(nil), "b": b},
		{"a": b, "b": a},
	} {
		if _, err := Run(t.Context(), s, m, p, RunOptions{}); err == nil || s.rows != nil {
			t.Fatalf("providers %v: err %v, registered %v", p, err, s.rows != nil)
		}
	}
	p := map[string]Provider{"a": a, "b": b}
	if r, err := Run(t.Context(), s, m, p, RunOptions{}); err != nil || r.Completed != 2 {
		t.Fatalf("correct providers: report %+v, err %v", r, err)
	}
}

func TestRunRejectsExcessAttempts(t *testing.T) {
	m := runPlan(t, 1, "one")
	s := &runStore{gate: func(Job, time.Time) Claim { return Claim{Attempt: MaxAttempts + 1} }}
	if _, err := Run(t.Context(), s, m, runProviders(m, runAnswer), RunOptions{}); err == nil || len(s.outcomes) != 0 {
		t.Fatalf("invalid attempt: err %v, outcomes %v", err, s.outcomes)
	}
}

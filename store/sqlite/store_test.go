package sqlite

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func opened(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, s.Close()) })
	return s
}

func profile() ts.Profile {
	return ts.Profile{ID: "a", Revision: "1", Protocol: ts.Chat, EndpointHash: strings.Repeat("a", 64),
		Model: "alias", ServedModel: "snapshot", MaxOutput: 4, InputBound: 6,
		Account: "shared", Currency: "USD", Cap: 10000, InputPrice: 2, OutputPrice: 3, Fee: 1,
		Pool: "shared", Concurrency: 2, RPM: 100, TPM: 1000}
}

func plan(t *testing.T, revision string, profiles ...ts.Profile) ts.Manifest {
	t.Helper()
	m, err := ts.Plan(ts.Config{Schema: ts.Schema, Experiment: "test", Revision: revision, Profiles: profiles}, []ts.Case{
		{ID: "z", Messages: []ts.Message{{Role: "user", Content: "first"}}},
		{ID: "a", Messages: []ts.Message{{Role: "user", Content: "second"}}},
	})
	check(t, err)
	return m
}

var epoch = time.Unix(100, 123).UTC()

type fixture struct {
	*Store
	m    ts.Manifest
	path string
	t    *testing.T
	ctx  context.Context
}

func setup(t *testing.T, profiles ...ts.Profile) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test #50%.db")
	f := &fixture{opened(t, path), plan(t, "1", profiles...), path, t, t.Context()}
	check(t, f.Register(f.ctx, f.m))
	return f
}

func (f *fixture) reopen() {
	f.t.Helper()
	check(f.t, f.Close())
	f.Store = opened(f.t, f.path)
}

func (f *fixture) claim(index int, after time.Duration, attempt int, reason string) ts.Claim {
	f.t.Helper()
	c, err := f.Claim(f.ctx, f.m.ID, f.m.Jobs[index].ID, epoch.Add(after))
	check(f.t, err)
	if c.Attempt != attempt || c.Reason != reason {
		f.t.Fatalf("job %d: claim %+v, want attempt %d, reason %q", index, c, attempt, reason)
	}
	return c
}

func (f *fixture) evidence(index int) ts.Evidence {
	f.t.Helper()
	rows, err := f.Evidence(f.ctx, f.m.ID)
	check(f.t, err)
	return rows[index]
}

func (f *fixture) balance(held, settled int64, paused bool) {
	f.t.Helper()
	b, err := f.Balances(f.ctx)
	check(f.t, err)
	if len(b) != 1 || b[0].Held != held || b[0].Settled != settled || b[0].Paused != paused {
		f.t.Fatalf("balances: %+v; want held=%d settled=%d paused=%v", b, held, settled, paused)
	}
}

func answer() ts.Outcome {
	return ts.Outcome{Kind: ts.Accepted, ServedModel: "snapshot", Text: " Î\n猫 ", Finish: "length",
		InputTokens: new(int64(2)), OutputTokens: new(int64(0))}
}

func TestRegisterPolicyAndIntegrity(t *testing.T) {
	f := setup(t, profile())
	check(t, f.Register(f.ctx, f.m))
	for _, change := range []func(*ts.Profile){
		func(p *ts.Profile) { p.Cap++ }, func(p *ts.Profile) { p.Currency = "EUR" },
		func(p *ts.Profile) { p.Concurrency++ }, func(p *ts.Profile) { p.RPM++ },
		func(p *ts.Profile) { p.TPM++ }, func(p *ts.Profile) { p.InputPrice++ },
		func(p *ts.Profile) { p.Account = "new" },
	} {
		p := profile()
		change(&p)
		m := plan(t, "2", p)
		if f.Register(f.ctx, m) == nil {
			t.Fatal("registered drift", p)
		}
		if _, err := f.Evidence(f.ctx, m.ID); err == nil {
			t.Fatal("part of failed registration persisted")
		}
	}
	f.balance(0, 0, false)
	p := profile()
	p.ID = "other"
	m := plan(t, "2", p, profile())
	check(t, f.Register(f.ctx, m))
	if _, err := f.Claim(f.ctx, f.m.ID, m.Jobs[0].ID, epoch); err == nil {
		t.Fatal("claimed a nonmember")
	}
	m.Jobs[0].Reserve = 0
	if f.Register(f.ctx, m) == nil {
		t.Fatal("registered tampered plan")
	}
}

func TestExclusiveOwnerAndRecovery(t *testing.T) {
	if path := os.Getenv("TRIALSET_LOCK_TEST_PATH"); path != "" && os.Args[len(os.Args)-1] == "lock-child" {
		if s, err := OpenExisting(path); err == nil {
			s.Close()
			t.Fatal("second process acquired database")
		}
		return
	}
	f := setup(t, profile())
	f.claim(0, 0, 1, "")
	exe, err := os.Executable()
	check(t, err)
	cmd := exec.CommandContext(f.ctx, exe, "-test.run=^TestExclusiveOwnerAndRecovery$", "--", "lock-child")
	cmd.Env = append(cmd.Environ(), "TRIALSET_LOCK_TEST_PATH="+f.path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("second process: %v: %s", err, out)
	}
	if f.evidence(0).State != ts.Running {
		t.Fatal("live attempt was recovered")
	}
	check(t, f.Close())
	mustRefuse(t, Create, f.path)
	f.Store, err = OpenExisting(f.path)
	check(t, err)
	defer f.Close()
	e := f.evidence(0)
	if e.State != ts.Blocked || e.Outcome.Kind != ts.Unknown || e.Cost != nil || e.Started != epoch {
		t.Fatal(e)
	}
	f.balance(25, 0, false)
	f.claim(0, 0, 0, "blocked")
	if f.Finish(f.ctx, e.Job.ID, 1, answer(), epoch) == nil {
		t.Fatal("late result replaced interruption")
	}
}

func TestRejectIncompatibleSchema(t *testing.T) {
	for _, ddl := range []string{"PRAGMA user_version=999", "DROP INDEX one_response", "PRAGMA application_id=0"} {
		t.Run(ddl, func(t *testing.T) {
			f := setup(t, profile())
			_, err := f.db.Exec(ddl)
			check(t, err)
			check(t, f.Close())
			if s, err := Open(f.path); err == nil {
				s.Close()
				t.Fatal("opened incompatible schema")
			}
		})
	}
}

func TestConcurrentBudget(t *testing.T) {
	p := profile()
	p.Cap, p.Fee = math.MaxInt64, math.MaxInt64-24
	f := setup(t, p)
	var wg sync.WaitGroup
	results := make([]ts.Claim, 2)
	for i := range results {
		wg.Go(func() {
			c, err := f.Claim(f.ctx, f.m.ID, f.m.Jobs[i].ID, epoch)
			if err != nil {
				t.Error(err)
			}
			results[i] = c
		})
	}
	wg.Wait()
	if results[0].Attempt+results[1].Attempt != 1 || results[0].Reason+results[1].Reason != "budget" {
		t.Fatal(results)
	}
	f.balance(math.MaxInt64, 0, false)
}

func TestRollingQuotaAcrossProfilesAndRestart(t *testing.T) {
	p := profile()
	p.TPM, p.RPM, p.Concurrency = 20, 2, 1
	q := p
	q.ID, q.InputBound = "b", 11
	f := setup(t, p, q)
	f.claim(0, 0, 1, "")
	f.claim(1, 0, 0, "concurrency")
	check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, answer(), epoch))
	if c := f.claim(1, time.Second, 0, "tpm"); c.Until != epoch.Add(time.Minute) {
		t.Fatal(c)
	}
	f.claim(2, time.Second, 1, "")
	check(t, f.Finish(f.ctx, f.m.Jobs[2].ID, 1, answer(), epoch.Add(time.Second)))
	f.reopen()
	if c := f.claim(3, time.Minute-time.Nanosecond, 0, "rpm"); c.Until != epoch.Add(61*time.Second) {
		t.Fatal(c)
	}
	f.claim(3, time.Minute, 0, "tpm")
	f.claim(3, 61*time.Second, 1, "")
	f.balance(35, 10, false)
}

func TestLimitedCooldownAndAttemptLimit(t *testing.T) {
	f := setup(t, profile())
	for n := 1; n <= ts.MaxAttempts; n++ {
		offset := time.Duration(n-1) * time.Second
		f.claim(0, offset, n, "")
		out := ts.Outcome{Kind: ts.Limited, RetryAfter: time.Second}
		check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, n, out, epoch.Add(offset)))
		f.reopen()
		if c := f.claim(1, offset, 0, "cooldown"); c.Until != epoch.Add(offset+time.Second) {
			t.Fatal(c)
		}
		f.balance(0, 0, false)
	}
	f.claim(0, time.Minute, 0, "blocked")
	if e := f.evidence(0); e.Attempt != ts.MaxAttempts || e.Outcome.RetryAfter != time.Second || *e.Cost != 0 {
		t.Fatal(e)
	}
}

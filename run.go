package trialset

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"time"

	"golang.org/x/time/rate"
)

// RunOptions controls local dispatch. Zero values select the defaults.
type RunOptions struct {
	Workers int              // Maximum simultaneous calls across all pools (default 1).
	Timeout time.Duration    // Deadline per provider call (default one minute).
	MaxWait time.Duration    // Longest single idle wait before returning (default 30s).
	Tools   map[string]Tool  `json:"-"` // Only explicitly declared tools can be invoked.
	Agents  map[string]Agent `json:"-"` // Optional custom dialogue controllers.
}

const runSaveTimeout = 10 * time.Second

type runQueue struct {
	profile   Profile
	provider  Provider
	jobs      []Job
	lastStart time.Time
	denial    Claim
	checked   int // relevant finishes when the claim was denied
}

type runPool struct {
	queues   []*runQueue
	next     int
	active   int
	finished int
	limit    int
	pace     *rate.Limiter
	cooldown time.Time
	reason   string
}

type runResult struct {
	pool     *runPool
	queue    *runQueue
	job      Job
	attempt  int
	try      int
	turns    []Turn
	stageErr error
	out      Outcome
}

type runner struct {
	RunOptions
	store           Store
	id              string
	cases           map[string]Case
	turns           map[string][]Turn
	pools           []*runPool
	next            int
	active          int
	finished        int
	accountFinishes map[string]int
	denied          map[string]string
	results         chan runResult
}

// Run dispatches pending jobs to providers keyed by profile ID. Store.Claim
// authorizes every start, including retries. A nil error can accompany missing
// answers; inspect Report.Missing for jobs requiring a later run or review.
func Run(ctx context.Context, s Store, m Manifest, providers map[string]Provider, opts RunOptions) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	if err := m.Validate(); err != nil {
		return Report{}, err
	}
	if opts.Workers < 0 || opts.Timeout < 0 || opts.MaxWait < 0 {
		return Report{}, errors.New("run options must be nonnegative")
	}
	opts.Workers = min(cmp.Or(opts.Workers, 1), len(m.Jobs))
	opts.Timeout = cmp.Or(opts.Timeout, time.Minute)
	opts.MaxWait = cmp.Or(opts.MaxWait, 30*time.Second)
	r := runner{
		RunOptions: opts, store: s, id: m.ID,
		cases:           make(map[string]Case, len(m.Cases)),
		turns:           make(map[string][]Turn),
		accountFinishes: make(map[string]int),
		denied:          make(map[string]string),
		results:         make(chan runResult, opts.Workers),
	}
	if err := r.prepare(ctx, m, providers); err != nil {
		return Report{}, err
	}
	if err := recordRun(ctx, s, m, opts); err != nil {
		return Report{}, err
	}
	calls, cancel := context.WithCancel(ctx)
	err := r.schedule(calls)
	cancel()
	// Keep the store usable briefly after cancellation. Never retry a failed
	// write: it may have committed. Other in-flight answers can still be saved.
	if err != nil {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), runSaveTimeout)
		defer stop()
		ctx = cleanup
		err = errors.Join(err, r.drain(cleanup))
	}
	report, statusErr := Status(ctx, s, m)
	if statusErr != nil {
		return report, errors.Join(err, statusErr)
	}
	r.explain(report.Missing)
	return report, err
}

func nilProvider(p Provider) bool {
	v := reflect.ValueOf(p)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

func (r *runner) prepare(ctx context.Context, m Manifest, providers map[string]Provider) error {
	for _, c := range m.Cases {
		if err := r.checkBindings(c); err != nil {
			return err
		}
		r.cases[c.ID] = c
	}
	pools := make(map[string]*runPool)
	queues := make(map[string]*runQueue)
	for _, p := range m.Config.Profiles {
		provider := providers[p.ID]
		if nilProvider(provider) {
			return fmt.Errorf("missing provider for profile %q", p.ID)
		}
		if checker, ok := provider.(interface{ CheckProfile(Profile) error }); ok {
			profile := p
			if p.Temperature != nil {
				profile.Temperature = new(*p.Temperature)
			}
			if err := checker.CheckProfile(profile); err != nil {
				return fmt.Errorf("provider for profile %q: %w", p.ID, err)
			}
		}
		pool := pools[p.Pool]
		if pool == nil {
			pool = &runPool{limit: p.Concurrency, pace: rate.NewLimiter(rate.Limit(p.RPM)/60, 1)}
			pools[p.Pool] = pool
			r.pools = append(r.pools, pool)
		}
		q := &runQueue{profile: p, provider: provider}
		queues[p.ID] = q
		pool.queues = append(pool.queues, q)
	}
	if err := r.store.Register(ctx, m); err != nil {
		return err
	}
	rows, err := r.store.Evidence(ctx, m.ID)
	if err != nil {
		return err
	}
	if len(rows) != len(m.Jobs) {
		return errors.New("store returned incomplete job list")
	}
	for i, e := range rows {
		if e.Job != m.Jobs[i] {
			return fmt.Errorf("store returned unexpected job at index %d", i)
		}
		q := queues[e.Job.ProfileID]
		if e.Attempt > 0 && e.Started.After(q.lastStart) {
			q.lastStart = e.Started
		}
		switch e.State {
		case Pending:
			if err := ValidateTrace(e, r.cases[e.Job.CaseID]); err != nil {
				return err
			}
			if len(e.Turns) > 0 {
				r.turns[e.Job.ID] = e.Turns
			}
			q.jobs = append(q.jobs, e.Job)
		case Running, Blocked, Complete:
			continue
		default:
			return fmt.Errorf("invalid job state at index %d", i)
		}
	}
	// Resume both rotations after the latest start, even if it already finished.
	// Break timestamp ties in favor of the last matching profile and pool.
	var latest time.Time
	for pi, pool := range r.pools {
		var poolLatest time.Time
		for qi, q := range pool.queues {
			if !q.lastStart.IsZero() && !q.lastStart.Before(poolLatest) {
				poolLatest = q.lastStart
				pool.next = (qi + 1) % len(pool.queues)
			}
		}
		if !poolLatest.IsZero() && !poolLatest.Before(latest) {
			latest = poolLatest
			r.next = (pi + 1) % len(r.pools)
		}
	}
	return nil
}

func (r *runner) explain(missing []Gap) {
	reasons := r.denied
	for _, pool := range r.pools {
		for _, q := range pool.queues {
			for _, job := range q.jobs {
				reasons[job.ID] = cmp.Or(q.denial.Reason, pool.reason)
			}
		}
	}
	for i, gap := range missing {
		if reason := reasons[gap.JobID]; reason != "" {
			missing[i].Reason = reason
		}
	}
}

func (r *runner) schedule(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var wake <-chan time.Time
		if r.active < r.Workers && len(r.results) == 0 {
			started, next, err := r.dispatch(ctx)
			if err != nil {
				return err
			}
			if started {
				continue
			}
			wait := time.Until(next)
			if r.active == 0 && (next.IsZero() || wait > r.MaxWait) {
				return nil
			}
			if !next.IsZero() {
				wake = time.After(wait)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		case res := <-r.results:
			save, cancel := context.WithTimeout(context.WithoutCancel(ctx), runSaveTimeout)
			err := r.finish(save, res)
			cancel()
			if err != nil {
				return err
			}
		}
	}
}

// Pauses persist for the run. Budget is shared by account, concurrency by pool.
func (r *runner) relevantFinishes(pool *runPool, q *runQueue) int {
	switch q.denial.Reason {
	case "account paused", "profile paused":
		return 0
	case "budget", "processing":
		return r.accountFinishes[q.profile.Account]
	case "concurrency":
		return pool.finished
	default:
		return r.finished
	}
}

// Rotate both pools and profiles after a start. A profile's pending jobs share
// the same resource bounds, so one denial covers its queue until time or a
// settlement helps.
func (r *runner) dispatch(ctx context.Context) (bool, time.Time, error) {
	var next time.Time
	wakeAt := func(t time.Time) {
		if !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	for i := range r.pools {
		pi := (r.next + i) % len(r.pools)
		pool := r.pools[pi]
		if pool.active >= pool.limit {
			continue
		}
		for j := range pool.queues {
			qi := (pool.next + j) % len(pool.queues)
			q := pool.queues[qi]
			if len(q.jobs) == 0 {
				continue
			}
			if ctx.Err() != nil || len(r.results) > 0 {
				return false, time.Time{}, ctx.Err()
			}
			now := time.Now()
			if q.denial.Until.After(now) || (q.denial.Reason != "" && q.denial.Until.IsZero() && q.checked == r.relevantFinishes(pool, q)) {
				wakeAt(q.denial.Until)
				continue
			}
			if pool.cooldown.After(now) {
				pool.reason = "cooldown"
				wakeAt(pool.cooldown)
				break
			}
			// Never sleep inside a pool or consume its token for a denied claim.
			slot := pool.pace.ReserveN(now, 1)
			if delay := slot.DelayFrom(now); delay > 0 {
				slot.CancelAt(now)
				pool.reason = "request pacing"
				wakeAt(now.Add(delay))
				break
			}
			job := q.jobs[0]
			claim, err := r.store.Claim(ctx, r.id, job.ID, now)
			if err != nil {
				return false, time.Time{}, err
			}
			if claim.Attempt == 0 {
				slot.CancelAt(now)
				if claim.Reason == "case cost limit" || claim.Reason == "case token limit" {
					r.denied[job.ID] = claim.Reason
					q.jobs, q.denial = q.jobs[1:], Claim{}
					return true, time.Time{}, nil
				}
				if !claim.Until.After(now) {
					claim.Until = time.Time{}
				}
				q.denial = claim
				q.checked = r.relevantFinishes(pool, q)
				wakeAt(claim.Until)
				continue
			}
			turns := r.turns[job.ID]
			prior := 0
			if len(turns) > 0 {
				prior = turns[len(turns)-1].Attempt
			}
			try := claim.Attempt - prior
			if try < 1 || try > MaxAttempts || claim.Try != 0 && claim.Try != try || len(turns) >= max(1, job.TurnLimit) {
				return false, time.Time{}, fmt.Errorf("invalid claim attempt %d", claim.Attempt)
			}
			q.jobs, q.denial = q.jobs[1:], Claim{}
			pool.reason = ""
			r.next = (pi + 1) % len(r.pools)
			pool.next = (qi + 1) % len(pool.queues)
			pool.active++
			r.active++
			c := r.cases[job.CaseID]
			req := turnRequest(q.profile, c, turns)
			go r.generate(ctx, req, runResult{pool: pool, queue: q, job: job, attempt: claim.Attempt, try: try, turns: turns})
			return true, time.Time{}, nil
		}
	}
	return false, next, nil
}

func (r *runner) generate(ctx context.Context, req Request, res runResult) {
	call, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	if call.Err() != nil {
		res.out = Outcome{Kind: NotSent, Code: "canceled"}
	} else {
		res.out = res.queue.provider.Generate(call, req)
		cancel()
		// The network deadline must never discard a reply already returned.
		work, stop := context.WithTimeout(context.WithoutCancel(ctx), runSaveTimeout/2)
		defer stop()
		r.advance(work, &res)
	}
	r.results <- res
}

func (r *runner) finish(ctx context.Context, res runResult) error {
	r.active--
	res.pool.active--
	out := res.out
	if out.Kind == Limited && out.RetryAfter <= 0 {
		base := time.Second << (res.try - 1)
		out.RetryAfter = base + rand.N(base/2)
	}
	now := time.Now()
	if err := r.store.Finish(ctx, res.job.ID, res.attempt, out, now); err != nil {
		return errors.Join(res.stageErr, err)
	}
	if res.stageErr != nil {
		return res.stageErr
	}
	r.finished++
	res.pool.finished++
	r.accountFinishes[res.queue.profile.Account]++
	if out.Kind == Continued {
		e, err := r.store.(progressStore).Progress(ctx, res.job.ID)
		if err != nil {
			return err
		}
		if e.Job != res.job || e.Attempt != res.attempt {
			return errors.New("unexpected continuation record")
		}
		if e.State == Pending {
			if len(e.Turns) != len(res.turns)+1 {
				return errors.New("missing continuation")
			}
			if err := ValidateTrace(e, r.cases[e.Job.CaseID]); err != nil {
				return err
			}
			r.turns[res.job.ID] = e.Turns
			res.queue.jobs = append(res.queue.jobs, res.job)
		}
	} else if out.Kind != Limited {
		delete(r.turns, res.job.ID)
	}
	if out.Kind == Limited || out.Kind == Unknown && out.RetryAfter > 0 {
		if until := now.Add(out.RetryAfter); until.After(res.pool.cooldown) {
			res.pool.cooldown = until
		}
		if out.Kind == Limited && res.try < MaxAttempts {
			res.queue.jobs = append(res.queue.jobs, res.job)
		}
	}
	return nil
}

func (r *runner) drain(ctx context.Context) error {
	var err error
	for r.active > 0 {
		select {
		case res := <-r.results:
			err = errors.Join(err, r.finish(ctx, res))
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		}
	}
	return err
}

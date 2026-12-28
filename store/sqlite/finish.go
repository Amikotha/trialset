package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/shanthropic/trialset"
)

type attempt struct {
	profile                    trialset.Profile
	profileID                  int64
	state                      trialset.State
	started, reserved, settled int64
	tokens                     int64
	actual                     *int64
	turn, turnLimit, tries     int
	staged                     []byte
	caseTokenLimit             int64
	reported                   trialset.Outcome
}

func outstanding(ctx context.Context, tx *sql.Tx, job string, number int) (attempt, error) {
	var a attempt
	var body, reported []byte
	err := tx.QueryRowContext(ctx, `SELECT p.body,p.id,j.state,t.started,t.reserved,b.settled,b.tokens,t.actual_tokens,
		j.turn,max(1,j.turn_limit),j.tries,t.staged,j.case_token_limit,t.outcome
		FROM jobs j JOIN profiles p ON p.id=j.profile JOIN accounts b ON b.id=p.account
		JOIN attempts t ON t.job=j.id AND t.number=j.attempt
		LEFT JOIN resolutions r ON r.job=t.job AND r.number=t.number
		WHERE j.id=? AND j.attempt=? AND t.cost IS NULL AND r.job IS NULL`, job, number).
		Scan(&body, &a.profileID, &a.state, &a.started, &a.reserved, &a.settled, &a.tokens, &a.actual,
			&a.turn, &a.turnLimit, &a.tries, &a.staged, &a.caseTokenLimit, &reported)
	if err == sql.ErrNoRows {
		return a, errors.New("sqlite: no outstanding reservation for this job and attempt")
	}
	if err != nil {
		return a, err
	}
	if err = json.Unmarshal(body, &a.profile, json.RejectUnknownMembers(true)); err == nil && reported != nil {
		err = json.Unmarshal(reported, &a.reported)
	}
	return a, err
}

func (a attempt) settle(ctx context.Context, tx *sql.Tx, cost int64) error {
	if cost < 0 || cost > math.MaxInt64-a.settled {
		return errors.New("sqlite: settlement outside account range")
	}
	return requireOne(tx.ExecContext(ctx, `UPDATE accounts SET held=held-?,settled=settled+?,paused=paused OR ? WHERE id=?`,
		a.reserved, cost, cost > a.reserved, a.profile.Account))
}

func (a attempt) pause(ctx context.Context, tx *sql.Tx) error {
	return requireOne(tx.ExecContext(ctx, `UPDATE accounts SET paused=1 WHERE id=?`, a.profile.Account))
}

func (a attempt) pauseProfile(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO paused_profiles(profile) VALUES(?) ON CONFLICT DO NOTHING`, a.profileID)
	return err
}

func (a attempt) addTokens(ctx context.Context, tx *sql.Tx, n int64) error {
	if n < 0 || n > math.MaxInt64-a.tokens {
		return errors.New("sqlite: token count outside account range")
	}
	return requireOne(tx.ExecContext(ctx, `UPDATE accounts SET tokens=tokens+? WHERE id=?`, n, a.profile.Account))
}

// minimumUsage finds the least expensive split consistent with every reported
// counter. Inferred tokens are only for checking overruns, never settlement.
func minimumUsage(p trialset.Profile, out trialset.Outcome) (input, output int64, valid bool) {
	if out.InputTokens != nil {
		input = *out.InputTokens
	}
	if out.OutputTokens != nil {
		output = *out.OutputTokens
	}
	if !out.ValidUsage() {
		return 0, 0, false
	}
	if out.TotalTokens == nil || out.InputTokens != nil && out.OutputTokens != nil {
		return input, output, true
	}
	total := *out.TotalTokens
	switch {
	case out.InputTokens != nil:
		return input, total - input, true
	case out.OutputTokens != nil:
		return total - output, output, true
	case p.InputPrice <= p.OutputPrice:
		return total, 0, true
	default:
		return 0, total, true
	}
}

// An uncertain charge stays held even if it is large enough to stop dispatch.
func (a *attempt) usageCost(ctx context.Context, tx *sql.Tx, out *trialset.Outcome) (*int64, error) {
	input, output, valid := minimumUsage(a.profile, *out)
	if !valid {
		// A provider supplied contradictory accounting data. Fail closed and
		// retain the reported counters for reconciliation.
		out.Kind, out.Code = trialset.Quarantined, "invalid_usage"
		return nil, a.pause(ctx, tx)
	}
	total := input + output
	switch out.Kind {
	case trialset.NotSent, trialset.Limited, trialset.Rejected:
		if total == 0 && !out.HasResponse() {
			a.actual = new(int64)
			return new(int64), nil
		}
		// Meter consistent counters, but neither release the hold nor retry.
		out.Kind, out.Code = trialset.Quarantined, "contradictory_usage"
		if out.HasResponse() {
			out.Code = "contradictory_response"
		}
	}
	// A reported total can be metered even when the split needed for
	// pricing is missing. Zero-only Chat usage is an unknown charge.
	complete := out.InputTokens != nil && out.OutputTokens != nil
	if (total > 0 && (complete || out.TotalTokens != nil)) || a.profile.Protocol == trialset.Echo {
		if total > math.MaxInt64-a.tokens {
			return nil, a.pause(ctx, tx)
		}
		a.actual = &total
		if total > 0 {
			if err := a.addTokens(ctx, tx, total); err != nil {
				return nil, err
			}
		}
	}
	amount, err := a.profile.Cost(input, output)
	if err != nil || amount > math.MaxInt64-a.settled {
		return nil, a.pause(ctx, tx)
	}
	if (out.Kind == trialset.Accepted || out.Kind == trialset.Continued) &&
		((complete && total > 0) || a.profile.Protocol == trialset.Echo) {
		return &amount, nil
	}
	if amount > a.reserved {
		return nil, a.pause(ctx, tx)
	}
	return nil, nil
}

func stageBody(out trialset.Outcome) ([]byte, error) {
	// RetryAfter is excluded from the JSON checkpoint and only applies to failures.
	if out.Kind != trialset.Accepted || out.Next != nil || out.Submission != nil || out.Limit != "" || out.Finish == "submit" || out.RetryAfter != 0 {
		return nil, errors.New("sqlite: expected an accepted candidate before processing")
	}
	return json.Marshal(out)
}

// Stage checkpoints a sanitized answer before a local callback. The hold and
// account dispatch barrier remain in effect until the attempt ends.
func (s *Store) Stage(ctx context.Context, jobID string, attempt int, out trialset.Outcome) error {
	body, err := stageBody(out)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		a, err := outstanding(ctx, tx, jobID, attempt)
		if err != nil {
			return err
		}
		if a.state != trialset.Running || out.ServedModel != a.profile.ExpectedModel() {
			return errors.New("sqlite: staged outcome does not match a running attempt")
		}
		return requireOne(tx.ExecContext(ctx, `UPDATE attempts SET staged=?
			WHERE job=? AND number=? AND ended IS NULL AND staged IS NULL`, body, jobID, attempt))
	})
}

// Undo only the controller's changes before comparing the persisted candidate.
func matchesStage(ctx context.Context, staged []byte, out trialset.Outcome) bool {
	switch {
	case out.Kind == trialset.Continued && out.Next != nil:
		out.Kind, out.Next = trialset.Accepted, nil
	case out.Finish == "submit":
		if out.Submission == nil || out.Refusal != "" || len(out.ToolCalls) != 1 || out.ToolCalls[0].Name != "submit" {
			return false
		}
		answer, err := trialset.BuiltinTools()["submit"].Call(ctx, out.ToolCalls[0].Arguments)
		if err != nil || answer != *out.Submission {
			return false
		}
		out.Finish, out.Submission = "tool_calls", nil
	default:
		out.Limit = ""
	}
	body, err := stageBody(out)
	return err == nil && bytes.Equal(body, staged)
}

// Finish records a single outcome. An accepted answer is final even if the
// operator must later reconcile its cost. Ambiguous results retain their hold.
func (s *Store) Finish(ctx context.Context, job string, number int, out trialset.Outcome, now time.Time) error {
	if !instant(now.UnixNano()).Equal(now) {
		return errors.New("sqlite: finish time outside supported range")
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		a, err := outstanding(ctx, tx, job, number)
		if err != nil {
			return err
		}
		if a.state != trialset.Running {
			return errors.New("sqlite: attempt is not running")
		}
		if a.staged != nil && !matchesStage(ctx, a.staged, out) {
			return errors.New("sqlite: outcome conflicts with staged response")
		}
		ended := max(now.UnixNano(), a.started)
		state := trialset.Blocked
		var response string
		p := a.profile
		if (out.Kind == trialset.Continued) != (out.Next != nil) || (out.Kind == trialset.Continued && a.turn >= a.turnLimit) {
			return errors.New("sqlite: invalid continuation or turn limit reached")
		}
		if (out.Kind == trialset.Accepted || out.Kind == trialset.Continued) && out.ServedModel != p.ExpectedModel() {
			out.Kind, out.Code = trialset.Quarantined, "model_mismatch"
		}
		if out.Kind == trialset.Quarantined && out.Code == "model_mismatch" {
			if err := a.pauseProfile(ctx, tx); err != nil {
				return err
			}
		}
		cost, err := a.usageCost(ctx, tx, &out)
		if err != nil {
			return err
		}
		switch out.Kind {
		case trialset.Accepted:
			state = trialset.Complete
			response, err = trialset.ResponseID(job, number, out)
			if err != nil {
				return err
			}
		case trialset.Continued:
			if cost != nil {
				state = trialset.Pending
				a.turn, a.tries = a.turn+1, 0
			}
		case trialset.Limited, trialset.NotSent:
			if a.tries < trialset.MaxAttempts {
				state = trialset.Pending
			}
		case trialset.Rejected:
			if out.Code == "billing" {
				if err := a.pause(ctx, tx); err != nil {
					return err
				}
			} else if err := a.pauseProfile(ctx, tx); err != nil {
				return err
			}
		case trialset.Unknown, trialset.Quarantined:
			// No evidence of a safe replay or final charge.
		default:
			out.Kind, out.Code = trialset.Unknown, "invalid_outcome"
		}
		if err := updateCooldown(ctx, tx, p.Pool, ended, out); err != nil {
			return err
		}
		body, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if cost != nil {
			if err := a.settle(ctx, tx, *cost); err != nil {
				return err
			}
		}
		if err := requireOne(tx.ExecContext(ctx, `UPDATE attempts SET ended=?,outcome=?,retry_ns=?,response=nullif(?,''),cost=?,actual_tokens=?
			WHERE job=? AND number=? AND ended IS NULL`, ended, body, int64(out.RetryAfter), response, cost, a.actual, job, number)); err != nil {
			return err
		}
		return requireOne(tx.ExecContext(ctx, `UPDATE jobs SET state=?,turn=?,tries=? WHERE id=? AND state='running' AND attempt=?`,
			string(state), a.turn, a.tries, job, number))
	})
}

// Resolve appends an operator decision without modifying the original attempt.
// A paid continuation advances the job. Retrying the same turn requires
// explicit confirmation of non-generation and an available try.
func (s *Store) Resolve(ctx context.Context, r trialset.Resolution) error {
	if r.Attempt < 1 || r.Attempt > trialset.MaxAttempts*trialset.MaxTurns || r.Cost == nil || *r.Cost < 0 ||
		strings.TrimSpace(r.Reason) == "" || strings.TrimSpace(r.Evidence) == "" {
		return errors.New("sqlite: resolution requires an attempt, cost, reason and evidence")
	}
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		a, err := outstanding(ctx, tx, r.JobID, r.Attempt)
		if err != nil {
			return err
		}
		if a.state != trialset.Blocked && (a.state != trialset.Complete || r.NoGeneration || r.Retry) {
			return errors.New("sqlite: resolution conflicts with recorded job state")
		}
		continued := a.reported.Kind == trialset.Continued
		if continued && (r.NoGeneration || r.Retry || a.turn >= a.turnLimit) {
			return errors.New("sqlite: cannot retry or discard a continued turn")
		}
		if r.Retry && (!r.NoGeneration || a.tries >= trialset.MaxAttempts) {
			return errors.New("sqlite: retry requires confirmed non-generation and an available attempt")
		}
		if a.profile.Protocol == trialset.Echo && *r.Cost != 0 {
			return errors.New("sqlite: echo requires a zero cost")
		}
		if err := a.resolveTokens(ctx, tx, r); err != nil {
			return err
		}
		if err := a.settle(ctx, tx, *r.Cost); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO resolutions(job,number,recorded,cost,body) VALUES(?,?,?,?,?)`,
			r.JobID, r.Attempt, time.Now().UnixNano(), *r.Cost, body); err != nil {
			return err
		}
		if continued {
			a.turn, a.tries = a.turn+1, 0
		}
		if r.Retry || continued {
			return requireOne(tx.ExecContext(ctx, `UPDATE jobs SET state='pending',turn=?,tries=? WHERE id=? AND state='blocked' AND attempt=?`,
				a.turn, a.tries, r.JobID, r.Attempt))
		}
		return nil
	})
}

func (a attempt) resolveTokens(ctx context.Context, tx *sql.Tx, r trialset.Resolution) error {
	out := a.reported
	if r.Tokens != nil && *r.Tokens < 0 {
		return errors.New("sqlite: negative resolved token usage")
	}
	if r.NoGeneration {
		// Reserved controller fields are stripped from invalid provider
		// replies. Their absence cannot establish that no generation ran.
		if a.staged != nil || out.HasResponse() || out.Code == "invalid_provider_state" {
			return errors.New("sqlite: non-generation conflicts with recorded response")
		}
		for _, n := range []*int64{out.InputTokens, out.OutputTokens, out.TotalTokens, a.actual, r.Tokens} {
			if n != nil && *n > 0 {
				return errors.New("sqlite: non-generation conflicts with token usage")
			}
		}
		// A confirmed non-generation ends an ambiguous streak. Never shorten
		// a cooldown already imposed by the pool.
		return requireOne(tx.ExecContext(ctx, `UPDATE pools SET failures=0 WHERE id=?`, a.profile.Pool))
	}
	if a.actual != nil {
		if r.Tokens != nil && *r.Tokens != *a.actual {
			return errors.New("sqlite: resolution conflicts with reported tokens")
		}
		return nil
	}
	if r.Tokens == nil {
		if a.caseTokenLimit > 0 || (a.profile.TokenLimit > 0 && a.profile.Protocol != trialset.Echo) {
			return errors.New("sqlite: resolution requires token usage")
		}
		return nil
	}
	if *r.Tokens == 0 && (a.profile.Protocol == trialset.Chat || a.caseTokenLimit > 0) {
		return errors.New("sqlite: generated response requires positive token usage")
	}
	// Keep the floor for valid partial usage. A conflicting split or a total
	// that overflowed account storage needs an independent audited count.
	input, output, valid := minimumUsage(a.profile, out)
	partial := out.TotalTokens == nil && (out.InputTokens == nil || out.OutputTokens == nil)
	if valid && (partial || input+output <= math.MaxInt64-a.tokens) && *r.Tokens < input+output {
		return errors.New("sqlite: resolution below reported token usage")
	}
	return a.addTokens(ctx, tx, *r.Tokens)
}

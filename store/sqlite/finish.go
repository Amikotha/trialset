package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"math"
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

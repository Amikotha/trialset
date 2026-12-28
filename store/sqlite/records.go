package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"time"

	"github.com/shanthropic/trialset"
)

// Balances includes every account sharing this database.
func (s *Store) Balances(ctx context.Context) ([]trialset.Balance, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT id,currency,cap,settled,held,paused,tokens,token_limit,limit_mode
		FROM accounts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []trialset.Balance
	for rows.Next() {
		var b trialset.Balance
		if err := rows.Scan(&b.Account, &b.Currency, &b.Cap, &b.Settled, &b.Held, &b.Paused,
			&b.Tokens, &b.TokenLimit, &b.LimitMode); err != nil {
			return nil, err
		}
		result = append(result, b)
	}
	return result, rows.Err()
}

// Evidence returns all jobs in manifest order with the latest attempt, if any.
func (s *Store) Evidence(ctx context.Context, manifest string) ([]trialset.Evidence, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.evidence(ctx, manifest)
}

func (s *Store) evidence(ctx context.Context, manifest string) ([]trialset.Evidence, error) {
	return s.readJobs(ctx, manifestJobs, manifest, nil)
}

// Progress returns one job's latest state and committed continuation history.
func (s *Store) Progress(ctx context.Context, jobID string) (trialset.Evidence, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.readJobs(ctx, `WHERE j.id=? ORDER BY t.number`, jobID, nil)
	if err != nil {
		return trialset.Evidence{}, err
	}
	return rows[0], nil
}

const manifestJobs = `JOIN manifest_jobs m ON m.job=j.id WHERE m.manifest=? ORDER BY m.position,t.number`

// Fold each job's attempts in one ordered scan. A pending job may have no
// attempts yet. Keep the latest attempt even if it is also a continued turn.
func (s *Store) readJobs(ctx context.Context, selection, id string, audit *trialset.Audit) ([]trialset.Evidence, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT j.id,j.case_id,p.name,j.repeat,j.digest,j.reserve,j.turn_limit,j.state,j.attempt,
		coalesce(t.number,0),coalesce(t.pool,''),coalesce(t.tokens,0),t.actual_tokens,coalesce(t.reserved,0),
		t.started,t.ended,t.outcome,coalesce(t.retry_ns,0),coalesce(t.response,''),t.cost,t.legacy_cost,r.cost,r.recorded,
		CASE WHEN ?1 THEN r.body END,CASE WHEN ?1 THEN t.staged END
		FROM jobs j JOIN profiles p ON p.id=j.profile
		LEFT JOIN attempts t ON t.job=j.id
		LEFT JOIN resolutions r ON r.job=t.job AND r.number=t.number
		`+selection, audit != nil, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []trialset.Evidence
	for rows.Next() {
		job := trialset.Evidence{Schema: trialset.Schema}
		a := trialset.Attempt{Schema: trialset.Schema}
		var started, ended, recorded sql.NullInt64
		var body, resolution, staged []byte
		var resolvedCost *int64
		if err := rows.Scan(&job.Job.ID, &job.Job.CaseID, &job.Job.ProfileID, &job.Job.Repeat, &job.Job.Digest,
			&job.Job.Reserve, &job.Job.TurnLimit, &job.State, &job.Attempt,
			&a.Attempt, &a.Pool, &a.Tokens, &a.ActualTokens, &a.Reserved, &started, &ended, &body, &a.RetryNS,
			&a.ResponseID, &a.Cost, &a.LegacyCost, &resolvedCost, &recorded, &resolution, &staged); err != nil {
			return nil, err
		}
		if len(result) == 0 || result[len(result)-1].Job.ID != job.Job.ID {
			result = append(result, job)
		}
		if !started.Valid {
			continue
		}
		e := &result[len(result)-1]
		a.JobID, a.Started = e.Job.ID, instant(started.Int64)
		cost := cmp.Or(a.Cost, resolvedCost)
		if ended.Valid {
			a.Ended = instant(ended.Int64)
			a.Outcome = new(trialset.Outcome)
			if err := json.Unmarshal(body, a.Outcome, json.RejectUnknownMembers(true)); err != nil {
				return nil, err
			}
			a.Outcome.RetryAfter = time.Duration(a.RetryNS)
			if a.Outcome.Kind == trialset.Continued {
				e.Turns = append(e.Turns, trialset.Turn{Attempt: a.Attempt, Outcome: *a.Outcome, Cost: cost})
			}
		}
		if a.Attempt == e.Attempt {
			e.Started, e.Ended, e.Outcome, e.ResponseID, e.Cost = a.Started, a.Ended, a.Outcome, a.ResponseID, cost
		}
		if audit != nil {
			if staged != nil {
				a.Staged = new(trialset.Outcome)
				if err := json.Unmarshal(staged, a.Staged, json.RejectUnknownMembers(true)); err != nil || a.Staged.Kind != trialset.Accepted {
					return nil, errors.New("sqlite: invalid staged outcome")
				}
			}
			if recorded.Valid {
				a.Resolved = instant(recorded.Int64)
				a.Resolution = new(trialset.Resolution)
				if err := json.Unmarshal(resolution, a.Resolution, json.RejectUnknownMembers(true)); err != nil {
					return nil, err
				}
				if r := a.Resolution; r.JobID != a.JobID || r.Attempt != a.Attempt || r.Cost == nil || *r.Cost != *resolvedCost {
					return nil, errors.New("sqlite: inconsistent resolution")
				}
			}
			audit.Attempts = append(audit.Attempts, a)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(result) == 0 {
		if selection != manifestJobs {
			return nil, sql.ErrNoRows
		}
		return nil, errors.New("sqlite: no jobs for manifest")
	}
	return result, nil
}

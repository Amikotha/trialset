package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/shanthropic/trialset"
)

func instant(ns int64) time.Time { return time.Unix(0, ns).UTC() }

// EnforcesCaseLimits indicates that Claim checks cumulative, reconciled usage.
func (*Store) EnforcesCaseLimits() bool { return true }

// Claim commits the attempt, its budget hold and its full quota charge before
// returning a positive attempt number. Only cost is refundable on finish.
func (s *Store) Claim(ctx context.Context, manifestID, jobID string, now time.Time) (trialset.Claim, error) {
	var result trialset.Claim
	ns := now.UnixNano()
	if !instant(ns).Equal(now) || ns < math.MinInt64+int64(time.Minute) || ns > math.MaxInt64-int64(time.Minute) {
		return result, errors.New("sqlite: claim time outside supported range")
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		var state, account, mode, caseReason string
		var attempt, tries int
		var paused, profilePaused, busy, unknown, processing bool
		var reserve, cap, settled, held, tokens, tokenLimit int64
		var w window
		err := tx.QueryRowContext(ctx, `SELECT j.state,j.attempt,j.tries,j.reserve,a.id,a.cap,a.settled,a.held,a.paused,
			a.limit_mode,a.tokens,a.token_limit,
			EXISTS(SELECT 1 FROM attempts t JOIN jobs x ON x.id=t.job JOIN profiles y ON y.id=x.profile
				WHERE t.ended IS NULL AND t.staged IS NOT NULL AND y.account=a.id),
			CASE WHEN j.attempt>0 AND (j.case_token_limit>0 OR j.case_cost_limit>0) THEN (
				SELECT CASE
					WHEN j.case_token_limit>0 AND sum(coalesce(t.actual_tokens,CAST(r.body AS TEXT)->>'$.tokens',0))>=j.case_token_limit
						THEN 'case token limit'
					WHEN j.case_cost_limit>0 AND sum(coalesce(t.cost,r.cost))>=j.case_cost_limit THEN 'case cost limit'
					ELSE '' END
				FROM attempts t LEFT JOIN resolutions r ON r.job=t.job AND r.number=t.number WHERE t.job=j.id
			) ELSE '' END,
			CASE WHEN a.limit_mode='usage' OR a.token_limit>0 THEN EXISTS(
				SELECT 1 FROM attempts t JOIN jobs x ON x.id=t.job JOIN profiles y ON y.id=x.profile
				WHERE y.account=a.id AND t.cost IS NULL AND t.ended IS NOT NULL
				AND (a.limit_mode='usage' OR t.actual_tokens IS NULL)
				AND NOT EXISTS(SELECT 1 FROM resolutions r WHERE r.job=t.job AND r.number=t.number)
			) ELSE 0 END,
			EXISTS(SELECT 1 FROM paused_profiles WHERE profile=p.id),
			(SELECT count(*) FROM attempts WHERE pool=q.id AND ended IS NULL) >= q.concurrency,
			q.id,q.rpm,q.tpm,q.cooldown,q.as_of,q.requests,q.tokens,p.tokens
			FROM manifest_jobs m JOIN jobs j ON j.id=m.job JOIN profiles p ON p.id=j.profile
			JOIN accounts a ON a.id=p.account JOIN pools q ON q.id=p.pool
			WHERE m.manifest=? AND m.job=?`, manifestID, jobID).Scan(
			&state, &attempt, &tries, &reserve, &account, &cap, &settled, &held, &paused,
			&mode, &tokens, &tokenLimit, &processing, &caseReason, &unknown, &profilePaused, &busy,
			&w.pool, &w.rpm, &w.tpm, &w.cooldown, &w.asOf, &w.requests, &w.tokens, &w.weight)
		if err == sql.ErrNoRows {
			return errors.New("sqlite: job outside registered manifest")
		}
		if err != nil {
			return err
		}
		switch {
		case state != string(trialset.Pending):
			result.Reason = state
		case tries >= trialset.MaxAttempts:
			result.Reason = "attempt limit"
		case processing:
			result.Reason = "processing"
		case caseReason != "":
			result.Reason = caseReason
		case paused:
			result.Reason = "account paused"
		case profilePaused:
			result.Reason = "profile paused"
		case tokenLimit > 0 && tokens >= tokenLimit:
			result.Reason = "token limit"
		case unknown:
			result.Reason = "unsettled"
		case reserve > math.MaxInt64-held:
			result.Reason = "budget"
		case mode == "usage" && cap > 0 && settled >= cap:
			result.Reason = "budget"
		case mode != "usage" && (settled > cap || held > cap-settled || reserve > cap-settled-held):
			result.Reason = "budget"
		case busy:
			result.Reason = "concurrency"
		default:
			result, err = w.check(ctx, tx, ns)
		}
		if err != nil || result.Reason != "" {
			return err
		}
		if err := requireOne(tx.ExecContext(ctx, `UPDATE accounts SET held=held+? WHERE id=?`, reserve, account)); err != nil {
			return err
		}
		if err := requireOne(tx.ExecContext(ctx, `UPDATE pools SET as_of=?,requests=?,tokens=? WHERE id=?`,
			ns, w.requests+1, w.tokens+w.weight, w.pool)); err != nil {
			return err
		}
		if err := requireOne(tx.ExecContext(ctx, `UPDATE jobs SET state='running',attempt=attempt+1,tries=tries+1 WHERE id=? AND state='pending'`, jobID)); err != nil {
			return err
		}
		result.Attempt = attempt + 1
		result.Try = tries + 1
		_, err = tx.ExecContext(ctx, `INSERT INTO attempts(job,number,pool,tokens,reserved,started) VALUES(?,?,?,?,?,?)`,
			jobID, result.Attempt, w.pool, w.weight, reserve, ns)
		return err
	})
	if err != nil {
		return trialset.Claim{}, err
	}
	return result, nil
}

// Counters cover (asOf - one minute, asOf]. Advance them by subtracting
// only newly expired starts, so bursts don't rescan the entire minute per job.
type window struct {
	pool                               string
	rpm, tpm, requests, tokens, weight int64
	cooldown, asOf                     sql.NullInt64
}

func (w *window) check(ctx context.Context, tx *sql.Tx, ns int64) (trialset.Claim, error) {
	if w.cooldown.Valid && w.cooldown.Int64 > ns {
		return trialset.Claim{Reason: "cooldown", Until: instant(w.cooldown.Int64)}, nil
	}
	if w.asOf.Valid && w.asOf.Int64 > ns {
		return trialset.Claim{Reason: "clock moved backwards", Until: instant(w.asOf.Int64)}, nil
	}
	cutoff := ns - int64(time.Minute)
	if !w.asOf.Valid || w.asOf.Int64 <= cutoff {
		w.requests, w.tokens = 0, 0
	} else if ns > w.asOf.Int64 {
		var count, tokens int64
		err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(tokens),0) FROM attempts
			WHERE pool=? AND started>? AND started<=?`, w.pool, w.asOf.Int64-int64(time.Minute), cutoff).Scan(&count, &tokens)
		if err != nil {
			return trialset.Claim{}, err
		}
		w.requests -= count
		w.tokens -= tokens
	}
	if w.requests < w.rpm && w.tokens <= w.tpm-w.weight {
		return trialset.Claim{}, nil
	}
	reason := "tpm"
	if w.requests >= w.rpm {
		reason = "rpm"
	}
	// Find when enough starts will have expired for this particular weight.
	rows, err := tx.QueryContext(ctx, `SELECT started,tokens FROM attempts WHERE pool=? AND started>? ORDER BY started`, w.pool, cutoff)
	if err != nil {
		return trialset.Claim{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var started, tokens int64
		if err := rows.Scan(&started, &tokens); err != nil {
			return trialset.Claim{}, err
		}
		w.requests--
		w.tokens -= tokens
		if w.requests < w.rpm && w.tokens <= w.tpm-w.weight {
			return trialset.Claim{Reason: reason, Until: instant(started).Add(time.Minute)}, nil
		}
	}
	if err := rows.Err(); err != nil {
		return trialset.Claim{}, err
	}
	return trialset.Claim{}, errors.New("sqlite: inconsistent pool counters")
}

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/shanthropic/trialset"
)

// Throttling is independent of retry authorization. After two consecutive
// ambiguous failures, allow the pool to cool down for a minute. A concurrent
// successful finish can clear the streak but cannot shorten an existing wait.
func updateCooldown(ctx context.Context, tx *sql.Tx, pool string, ended int64, out trialset.Outcome) error {
	if out.Kind == trialset.NotSent {
		return nil
	}
	var delay time.Duration
	if out.Kind == trialset.Unknown || out.Kind == trialset.Limited {
		delay = out.RetryAfter
	}
	if out.Kind == trialset.Unknown {
		var failures int
		if err := tx.QueryRowContext(ctx, `UPDATE pools SET failures=min(failures+1,2) WHERE id=? RETURNING failures`, pool).Scan(&failures); err != nil {
			return err
		}
		if failures == 2 {
			delay = max(delay, time.Minute)
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE pools SET failures=0 WHERE id=? AND failures>0`, pool); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	until := int64(math.MaxInt64)
	if ended <= math.MaxInt64-int64(delay) {
		until = ended + int64(delay)
	}
	return requireOne(tx.ExecContext(ctx, `UPDATE pools SET cooldown=max(coalesce(cooldown,?),?) WHERE id=?`, until, until, pool))
}

// Resume clears an account pause, or a single paused profile identified by its
// public ID within the account. The account must be reconciled and have room
// for more usage. No job eligibility, limits or cooldowns are changed.
func (s *Store) Resume(ctx context.Context, account, profile, reason string) error {
	return s.resume(ctx, "", account, profile, reason)
}

// ResumeManifest restricts the target to an account or exact stored profile
// used by this manifest, even when another revision has the same public ID.
func (s *Store) ResumeManifest(ctx context.Context, manifestID, account, profile, reason string) error {
	if manifestID == "" {
		return errors.New("sqlite: resume requires a manifest")
	}
	return s.resume(ctx, manifestID, account, profile, reason)
}

func (s *Store) resume(ctx context.Context, manifestID, account, profile, reason string) error {
	if strings.TrimSpace(account) == "" || strings.TrimSpace(reason) == "" {
		return errors.New("sqlite: resume requires account and reason")
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var safe bool
		err := tx.QueryRowContext(ctx, `SELECT held=0 AND (cap=0 OR settled<cap)
			AND (token_limit=0 OR tokens<token_limit) AND NOT EXISTS (
				SELECT 1 FROM profiles p JOIN jobs j ON j.profile=p.id JOIN attempts t ON t.job=j.id
				LEFT JOIN resolutions r ON r.job=t.job AND r.number=t.number
				WHERE p.account=a.id AND t.cost IS NULL AND r.job IS NULL
			) FROM accounts a WHERE id=?`, account).Scan(&safe)
		if err != nil {
			return err
		}
		if !safe {
			return errors.New("sqlite: account has outstanding attempts or reached a limit")
		}
		// Identify the target before checking its pause. An unpaused namesake
		// in a different revision must never select a paused profile by mistake.
		var id *int64
		err = tx.QueryRowContext(ctx, `SELECT CASE WHEN ?2<>'' THEN min(id) END FROM profiles
			WHERE account=?1 AND (?2='' OR name=?2) AND (?3='' OR id IN (
				SELECT j.profile FROM manifest_jobs m JOIN jobs j ON j.id=m.job WHERE m.manifest=?3
			)) HAVING count(*)>0 AND (?2='' OR count(*)=1)`, account, profile, manifestID).Scan(&id)
		if err == sql.ErrNoRows {
			return errors.New("sqlite: missing or ambiguous resume target")
		}
		if err != nil {
			return err
		}
		if profile == "" {
			if err := requireOne(tx.ExecContext(ctx, `UPDATE accounts SET paused=0 WHERE id=? AND paused=1`, account)); err != nil {
				return err
			}
		} else {
			if err := requireOne(tx.ExecContext(ctx, `DELETE FROM paused_profiles WHERE profile=?`, id)); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO resumptions(account,profile,recorded,reason) VALUES(?,?,?,?)`,
			account, id, time.Now().UnixNano(), reason)
		return err
	})
}

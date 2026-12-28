package sqlite

import (
	"context"
	"database/sql"
	"math"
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

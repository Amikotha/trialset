package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/shanthropic/trialset"
)

// Register fixes the policy and job membership in the same transaction as the
// manifest. Later revisions may share jobs, including their existing attempts.
func (s *Store) Register(ctx context.Context, m trialset.Manifest) error {
	if err := trialset.Validate(m); err != nil {
		return err
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var same bool
		err := tx.QueryRowContext(ctx, `SELECT id=? AND body=? FROM manifests WHERE experiment=? AND revision=?`,
			m.ID, body, m.Config.Experiment, m.Config.Revision).Scan(&same)
		switch err {
		case nil:
			if !same {
				return errors.New("sqlite: experiment revision already has a different manifest")
			}
			return nil
		case sql.ErrNoRows:
		default:
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO manifests(id,experiment,revision,body) VALUES(?,?,?,?)`,
			m.ID, m.Config.Experiment, m.Config.Revision, body); err != nil {
			return err
		}
		profiles := make(map[string]int64, len(m.Config.Profiles))
		for _, p := range m.Config.Profiles {
			id, err := registerProfile(ctx, tx, p)
			if err != nil {
				return err
			}
			profiles[p.ID] = id
		}
		cases := make(map[string]*trialset.Case, len(m.Cases))
		for i := range m.Cases {
			cases[m.Cases[i].ID] = &m.Cases[i]
		}
		job, err := tx.PrepareContext(ctx, `INSERT INTO jobs(id,profile,case_id,repeat,digest,reserve,turn_limit,case_cost_limit,case_token_limit)
			VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`)
		if err != nil {
			return err
		}
		defer job.Close()
		// A shared job must still have the exact profile (including prices),
		// request identity, and reserve under which it was first recorded.
		link, err := tx.PrepareContext(ctx, `INSERT INTO manifest_jobs(manifest,position,job)
			SELECT ?,?,id FROM jobs WHERE id=? AND profile=? AND case_id=? AND repeat=? AND digest=? AND reserve=? AND turn_limit=?
			AND case_cost_limit=? AND case_token_limit=?`)
		if err != nil {
			return err
		}
		defer link.Close()
		for i, j := range m.Jobs {
			c := cases[j.CaseID]
			args := []any{j.ID, profiles[j.ProfileID], j.CaseID, j.Repeat, j.Digest, j.Reserve, j.TurnLimit, c.CostLimit, c.TokenLimit}
			if _, err := job.ExecContext(ctx, args...); err != nil {
				return err
			}
			if err := requireOne(link.ExecContext(ctx, append([]any{m.ID, i}, args...)...)); err != nil {
				return fmt.Errorf("sqlite: job %s conflicts with stored plan: %w", j.ID, err)
			}
		}
		return nil
	})
}

func registerProfile(ctx context.Context, tx *sql.Tx, p trialset.Profile) (int64, error) {
	// Both spellings must share the v2 profile identity and any active pause.
	// The original spelling is preserved in the immutable manifest.
	if p.LimitMode == "reserve" {
		p.LimitMode = ""
	}
	if err := requireOne(tx.ExecContext(ctx, `INSERT INTO accounts(id,currency,cap,token_limit,limit_mode) VALUES(?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET id=excluded.id WHERE currency=excluded.currency AND cap=excluded.cap
		AND token_limit=excluded.token_limit AND limit_mode=excluded.limit_mode`,
		p.Account, p.Currency, p.Cap, p.TokenLimit, p.LimitMode)); err != nil {
		return 0, fmt.Errorf("sqlite: account %s policy: %w", p.Account, err)
	}
	if err := requireOne(tx.ExecContext(ctx, `INSERT INTO pools(id,concurrency,rpm,tpm) VALUES(?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET id=excluded.id WHERE concurrency=excluded.concurrency AND rpm=excluded.rpm AND tpm=excluded.tpm`,
		p.Pool, p.Concurrency, p.RPM, p.TPM)); err != nil {
		return 0, fmt.Errorf("sqlite: pool %s policy: %w", p.Pool, err)
	}
	body, err := json.Marshal(p)
	if err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO profiles(name,revision,account,pool,tokens,body) VALUES(?,?,?,?,?,?)
		ON CONFLICT(body) DO UPDATE SET body=excluded.body RETURNING id`,
		p.ID, p.Revision, p.Account, p.Pool, p.InputBound+p.MaxOutput, string(body)).Scan(&id)
	return id, err
}

func requireOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("sqlite: conflicting or missing record")
	}
	return nil
}

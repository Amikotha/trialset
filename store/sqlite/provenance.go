package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"maps"
	"slices"

	"github.com/shanthropic/trialset"
)

// RecordProvenance appends an invocation to the registered manifest's history.
func (s *Store) RecordProvenance(ctx context.Context, event trialset.Provenance) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		return insertProvenance(ctx, tx, event)
	})
}

func insertProvenance(ctx context.Context, tx *sql.Tx, event trialset.Provenance) error {
	body, err := json.Marshal(event, json.Deterministic(true))
	if err != nil {
		return err
	}
	return requireOne(tx.ExecContext(ctx, `INSERT INTO provenance(manifest,body) VALUES(?,?)`, event.ManifestID, body))
}

// AuditSnapshot reads invocation history, attempts, operator actions, evidence
// and grades under the same lock as Snapshot. No writer can commit between reads.
func (s *Store) AuditSnapshot(ctx context.Context, id string) ([]trialset.Evidence, []trialset.Grade, trialset.Audit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	audit := trialset.Audit{Schema: trialset.Schema, ManifestID: id}
	evidence, err := s.readJobs(ctx, manifestJobs, id, &audit)
	if err != nil {
		return nil, nil, trialset.Audit{}, err
	}
	grades, err := s.grades(ctx, id)
	if err != nil {
		return nil, nil, trialset.Audit{}, err
	}
	if err := s.provenance(ctx, &audit); err != nil {
		return nil, nil, trialset.Audit{}, err
	}
	if err := s.resumptions(ctx, &audit); err != nil {
		return nil, nil, trialset.Audit{}, err
	}
	return evidence, grades, audit, nil
}

// Account-wide resumptions apply to all profiles on that account. For a
// profile-specific action, match the stored ID, since revisions can share names.
func (s *Store) resumptions(ctx context.Context, audit *trialset.Audit) error {
	rows, err := s.db.QueryContext(ctx, `WITH targets AS (
		SELECT DISTINCT p.id,p.name,p.account FROM manifest_jobs m
		JOIN jobs j ON j.id=m.job JOIN profiles p ON p.id=j.profile WHERE m.manifest=?
	)
	SELECT r.account,coalesce(t.name,''),r.recorded,r.reason FROM resumptions r
	LEFT JOIN targets t ON t.id=r.profile AND t.account=r.account
	WHERE t.id IS NOT NULL OR (r.profile IS NULL AND r.account IN (SELECT account FROM targets))
	ORDER BY r.id`, audit.ManifestID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r trialset.Resumption
		var recorded int64
		if err := rows.Scan(&r.Account, &r.Profile, &recorded, &r.Reason); err != nil {
			return err
		}
		r.Recorded = instant(recorded)
		audit.Resumptions = append(audit.Resumptions, r)
	}
	return rows.Err()
}

// A previous revision can include cases and profiles outside this export.
// Only include metadata for the exact jobs that both revisions contain.
type overlap struct {
	cases, profiles map[string]bool
}

func (o overlap) restrict(e *trialset.Provenance) {
	maps.DeleteFunc(e.Protocols, func(id string, _ trialset.ProtocolIdentity) bool { return !o.profiles[id] })
	maps.DeleteFunc(e.Keys, func(id string, _ []trialset.KeyIdentity) bool { return !o.cases[id] })
	if len(e.Scorers) > 0 {
		used := make(map[string]bool)
		for _, keys := range e.Keys {
			for _, key := range keys {
				used[key.Scorer] = true
			}
		}
		maps.DeleteFunc(e.Scorers, func(name, _ string) bool { return !used[name] })
	}
}

func (s *Store) sharedJobs(ctx context.Context, audit *trialset.Audit) (map[string]overlap, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT src.manifest,j.id,j.case_id,p.name FROM manifest_jobs src
		JOIN manifest_jobs dst ON dst.job=src.job AND dst.manifest=?
		JOIN jobs j ON j.id=src.job JOIN profiles p ON p.id=j.profile
		WHERE src.manifest<>dst.manifest AND src.manifest IN (SELECT manifest FROM provenance)
		ORDER BY src.manifest,dst.position`, audit.ManifestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	shared := make(map[string]overlap)
	audit.SharedJobs = make(map[string][]string)
	for rows.Next() {
		var manifest, job, caseID, profile string
		if err := rows.Scan(&manifest, &job, &caseID, &profile); err != nil {
			return nil, err
		}
		o, ok := shared[manifest]
		if !ok {
			o = overlap{cases: make(map[string]bool), profiles: make(map[string]bool)}
			shared[manifest] = o
		}
		o.cases[caseID], o.profiles[profile] = true, true
		audit.SharedJobs[manifest] = append(audit.SharedJobs[manifest], job)
	}
	return shared, rows.Err()
}

func (s *Store) provenance(ctx context.Context, audit *trialset.Audit) error {
	shared, err := s.sharedJobs(ctx, audit)
	if err != nil {
		return err
	}
	// Reuse the overlap query's IDs and order by insertion even when the host
	// clock has moved backwards. One parameter avoids SQLite's variable limit.
	ids, err := json.Marshal(slices.AppendSeq([]string{audit.ManifestID}, maps.Keys(shared)))
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT manifest,body FROM provenance
		WHERE manifest IN (SELECT value FROM json_each(?)) ORDER BY id`, string(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var manifest string
		var body []byte
		if err := rows.Scan(&manifest, &body); err != nil {
			return err
		}
		var e trialset.Provenance
		if err := json.Unmarshal(body, &e, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		if e.ManifestID != manifest {
			return errors.New("sqlite: inconsistent provenance manifest")
		}
		if manifest != audit.ManifestID {
			shared[manifest].restrict(&e)
		}
		audit.Events = append(audit.Events, e)
	}
	return rows.Err()
}

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/v2"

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

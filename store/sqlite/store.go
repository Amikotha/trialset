// Package sqlite stores private evaluation records in a local SQLite database.
package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/shanthropic/trialset"
)

// schema.sql is the frozen v2 baseline. New and migrated stores run the same DDL.
//
//go:embed schema.sql
var schemaV2 string

//go:embed v3.sql
var migrationV3 string

var schema = schemaV2 + "\n" + migrationV3

const applicationID = 0x54525354 // TRST
const version = 3

// Store has one connection. The lock spans initialization, recovery and all
// operations, including work between a committed claim and its finish.
type Store struct {
	db   *sql.DB
	lock *flock.Flock
	mu   sync.RWMutex // Close must wait for transactions to finish.
}

var _ trialset.Store = (*Store)(nil)

type openMode int

const (
	openOrCreate openMode = iota
	createOnly
	existingOnly
)

// Open creates or reopens a database in a private local directory. All
// processes must use the same filename and leave the .lock sidecar in place.
// An unfinished dispatch from the previous owner is never retried on open.
func Open(path string) (*Store, error) {
	return openStore(path, openOrCreate)
}

// Create exclusively creates a new store. It refuses existing files and
// orphaned SQLite sidecars, which may contain data from a previous store.
func Create(path string) (*Store, error) {
	return openStore(path, createOnly)
}

// OpenExisting recovers an initialized Trialset store. A missing or empty
// database is an error, so resuming a run cannot silently reset its budget.
func OpenExisting(path string) (*Store, error) {
	return openStore(path, existingOnly)
}

func openStore(path string, mode openMode) (*Store, error) {
	if path == "" || path == ":memory:" {
		return nil, errors.New("sqlite: local database path required")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	} else if mode == existingOnly || !os.IsNotExist(err) {
		return nil, err
	}
	lock := flock.New(path + ".lock")
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("sqlite: database already in use")
	}
	db, err := openDB(path, mode)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	s := &Store{db: db, lock: lock}
	if err := s.initialize(mode); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if err := s.recoverStaged(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

// A model reply survived but local processing may have had side effects. Keep
// the reply and its charge, mark the trajectory incomplete, and never run the
// callback again. The process lock remains held throughout recovery.
func (s *Store) recoverStaged() error {
	for {
		var job string
		var attempt int
		var body []byte
		err := s.db.QueryRow(`SELECT job,number,staged FROM attempts WHERE ended IS NULL AND staged IS NOT NULL LIMIT 1`).Scan(&job, &attempt, &body)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		var out trialset.Outcome
		if json.Unmarshal(body, &out, json.RejectUnknownMembers(true)) != nil || out.Kind != trialset.Accepted || out.Next != nil {
			return errors.New("sqlite: invalid staged reply")
		}
		out.Limit = "processing_interrupted"
		if err := s.Finish(context.Background(), job, attempt, out, time.Now()); err != nil {
			return err
		}
	}
}

func openDB(path string, mode openMode) (*sql.DB, error) {
	if mode == createOnly {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(path + suffix); err == nil {
				return nil, fmt.Errorf("sqlite: sidecar %s: %w", path+suffix, os.ErrExist)
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	if mode == existingOnly {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return nil, errors.New("sqlite: expected an initialized Trialset database")
		}
	} else {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err == nil {
			if err := f.Close(); err != nil {
				return nil, err
			}
		} else if mode == createOnly || !os.IsExist(err) {
			return nil, err
		}
	}
	// Only the exclusive open above may create a file. Keep the path literal
	// and require it to exist even if database/sql replaces a connection.
	db, err := driver.Open("file:"+url.PathEscape(path)+"?mode=rw", func(c *sqlite3.Conn) error {
		return c.Exec(`PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON; PRAGMA synchronous=FULL`)
	})
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// Close releases the database before dropping exclusive ownership.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.Join(s.db.Close(), s.lock.Close())
}

func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// The driver implements serializable writes with BEGIN IMMEDIATE.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) initialize(opening openMode) error {
	var app, ver, objects int
	err := s.db.QueryRow(`SELECT application_id, user_version, (SELECT count(*) FROM sqlite_schema)
		FROM pragma_application_id, pragma_user_version`).Scan(&app, &ver, &objects)
	if err != nil {
		return err
	}
	fresh := app == 0 && ver == 0 && objects == 0
	if fresh && opening == existingOnly {
		return errors.New("sqlite: uninitialized database")
	}
	if !fresh && opening == createOnly {
		return errors.New("sqlite: expected a new database")
	}
	if !fresh && (app != applicationID || (ver != 2 && ver != version)) {
		return fmt.Errorf("sqlite: incompatible database (application %d, version %d)", app, ver)
	}
	var mode string
	if err := s.db.QueryRow(`PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		return err
	}
	var fk, syncMode, timeout int
	err = s.db.QueryRow(`SELECT foreign_keys,synchronous,timeout FROM
		pragma_foreign_keys, pragma_synchronous, pragma_busy_timeout`).Scan(&fk, &syncMode, &timeout)
	if err != nil {
		return err
	}
	if mode != "wal" || fk != 1 || syncMode != 2 || timeout != 5000 {
		return errors.New("sqlite: required durability or foreign key settings unavailable")
	}
	return s.write(context.Background(), func(tx *sql.Tx) error {
		if fresh {
			_, err := tx.Exec(schema + fmt.Sprintf("\nPRAGMA application_id=%d; PRAGMA user_version=%d;", applicationID, version))
			return err
		}
		if ver == 2 {
			if err := checkSchema(tx, schemaV2); err != nil {
				return err
			}
			if _, err := tx.Exec(migrationV3); err != nil {
				return err
			}
			if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
				return err
			}
		}
		if err := checkSchema(tx, schema); err != nil {
			return err
		}
		body, err := json.Marshal(trialset.Outcome{Kind: trialset.Unknown, Code: "interrupted"})
		if err != nil {
			return err
		}
		// Keep both the reservation and the original window charge.
		if _, err := tx.Exec(`UPDATE jobs SET state='blocked' WHERE state='running'
			AND id IN (SELECT job FROM attempts WHERE ended IS NULL AND staged IS NULL)`); err != nil {
			return err
		}
		now := time.Now().UnixNano()
		// A crash is an unknown outcome for every unfinished invocation. Count
		// those outcomes toward the same cooldown as transport failures.
		if _, err = tx.Exec(`UPDATE pools SET failures=min(2,failures+n),
			cooldown=CASE WHEN failures+n>=2 THEN max(coalesce(cooldown,0),?) ELSE cooldown END
			FROM (SELECT pool,count(*) n FROM attempts WHERE ended IS NULL AND staged IS NULL GROUP BY pool) t
			WHERE pools.id=t.pool`, now+int64(time.Minute)); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE attempts SET outcome=?, ended=max(started,?) WHERE ended IS NULL AND staged IS NULL`, body, now)
		return err
	})
}

// Let SQLite render the expected definitions, including its ALTER TABLE rewrites.
func checkSchema(tx *sql.Tx, ddl string) error {
	ref, err := driver.Open(":memory:")
	if err != nil {
		return err
	}
	defer ref.Close()
	if _, err := ref.Exec(ddl); err != nil {
		return err
	}
	const definitions = `SELECT json_group_array(replace(sql,char(13,10),char(10)) ORDER BY name) FROM sqlite_schema
		WHERE sql IS NOT NULL AND name NOT GLOB 'sqlite_*'`
	var want, got string
	if err := ref.QueryRow(definitions).Scan(&want); err != nil {
		return err
	}
	if err := tx.QueryRow(definitions).Scan(&got); err != nil {
		return err
	}
	if want != got {
		return errors.New("sqlite: unexpected schema definition")
	}
	return nil
}

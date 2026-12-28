package sqlite

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func mustRefuse(t *testing.T, open func(string) (*Store, error), path string) {
	t.Helper()
	if s, err := open(path); err == nil {
		s.Close()
		t.Fatalf("unexpectedly opened %s", path)
	}
}

func TestOpenExistingRequiresInitializedStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	mustRefuse(t, OpenExisting, path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("missing store was created: %v", err)
	}
	check(t, os.WriteFile(path, nil, 0600))
	mustRefuse(t, Create, path)
	mustRefuse(t, OpenExisting, path)
	info, err := os.Stat(path)
	check(t, err)
	if info.Size() != 0 {
		t.Fatal("empty file was initialized")
	}
	db, err := sql.Open("sqlite3", path)
	check(t, err)
	_, err = db.Exec(`VACUUM`)
	check(t, err)
	check(t, db.Close())
	info, err = os.Stat(path)
	check(t, err)
	if info.Size() == 0 {
		t.Fatal("expected a SQLite header")
	}
	mustRefuse(t, OpenExisting, path)
	// Open retains its ability to initialize a blank SQLite database.
	opened(t, path)
}

func TestCreatePreservesOrphanedSidecars(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run(suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.db")
			check(t, os.WriteFile(path+suffix, []byte("original"), 0600))
			mustRefuse(t, Create, path)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("created database alongside orphan: %v", err)
			}
			data, err := os.ReadFile(path + suffix)
			check(t, err)
			if string(data) != "original" {
				t.Fatal("changed sidecar")
			}
		})
	}
}

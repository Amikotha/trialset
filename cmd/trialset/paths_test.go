package main

import (
	"os"
	"strings"
	"testing"
)

func TestDatabasePathConflicts(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, suffix := range []string{"", ".lock", "-wal", "-shm", "-journal"} {
		path := "state.db" + suffix
		for _, command := range []string{
			"export" + stateArgs + " -out ./" + path,
			"status -db ./state.db -plan " + path,
			"score" + stateArgs + " -revision v1 -keys " + path,
		} {
			if out := invoke(t, invalid, command); !strings.Contains(out, "conflicts") {
				t.Fatal(out)
			}
		}
	}
	if out := invoke(t, invalid, "export"+stateArgs+" -out state.db-wal/snapshot"); !strings.Contains(out, "conflicts") {
		t.Fatal(out)
	}
	for _, path := range []string{"state.db", "state.db.lock"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("preflight touched %s: %v", path, err)
		}
	}
}

func TestSidecarHardLink(t *testing.T) {
	fixture(t, echoProfile())
	if err := os.Link("keys.jsonl", "state.db-wal"); err != nil {
		t.Skip(err)
	}
	invoke(t, invalid, scoreArgs)
}

func TestDatabaseSymlinks(t *testing.T) {
	fixture(t, echoProfile())
	if err := os.Mkdir("real", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", "alias"); err != nil {
		t.Skip(err)
	}
	invoke(t, invalid, "export -plan plan.json -db alias/new.db -out real/new.db-shm")
	invoke(t, success, "status -plan plan.json -db real/state.db")
	if err := os.Symlink("real/state.db", "ledger"); err != nil {
		t.Fatal(err)
	}
	invoke(t, invalid, "export -plan plan.json -db ledger -out alias/state.db-journal")
}

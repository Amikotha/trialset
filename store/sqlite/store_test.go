package sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func opened(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, s.Close()) })
	return s
}

func profile() ts.Profile {
	return ts.Profile{ID: "a", Revision: "1", Protocol: ts.Chat, EndpointHash: strings.Repeat("a", 64),
		Model: "alias", ServedModel: "snapshot", MaxOutput: 4, InputBound: 6,
		Account: "shared", Currency: "USD", Cap: 10000, InputPrice: 2, OutputPrice: 3, Fee: 1,
		Pool: "shared", Concurrency: 2, RPM: 100, TPM: 1000}
}

func plan(t *testing.T, revision string, profiles ...ts.Profile) ts.Manifest {
	t.Helper()
	m, err := ts.Plan(ts.Config{Schema: ts.Schema, Experiment: "test", Revision: revision, Profiles: profiles}, []ts.Case{
		{ID: "z", Messages: []ts.Message{{Role: "user", Content: "first"}}},
		{ID: "a", Messages: []ts.Message{{Role: "user", Content: "second"}}},
	})
	check(t, err)
	return m
}

var epoch = time.Unix(100, 123).UTC()

type fixture struct {
	*Store
	m    ts.Manifest
	path string
	t    *testing.T
	ctx  context.Context
}

func setup(t *testing.T, profiles ...ts.Profile) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test #50%.db")
	f := &fixture{opened(t, path), plan(t, "1", profiles...), path, t, t.Context()}
	check(t, f.Register(f.ctx, f.m))
	return f
}

func (f *fixture) reopen() {
	f.t.Helper()
	check(f.t, f.Close())
	f.Store = opened(f.t, f.path)
}

func (f *fixture) evidence(index int) ts.Evidence {
	f.t.Helper()
	rows, err := f.Evidence(f.ctx, f.m.ID)
	check(f.t, err)
	return rows[index]
}

func (f *fixture) balance(held, settled int64, paused bool) {
	f.t.Helper()
	b, err := f.Balances(f.ctx)
	check(f.t, err)
	if len(b) != 1 || b[0].Held != held || b[0].Settled != settled || b[0].Paused != paused {
		f.t.Fatalf("balances: %+v; want held=%d settled=%d paused=%v", b, held, settled, paused)
	}
}

func TestRejectIncompatibleSchema(t *testing.T) {
	for _, ddl := range []string{"PRAGMA user_version=999", "DROP INDEX one_response", "PRAGMA application_id=0"} {
		t.Run(ddl, func(t *testing.T) {
			f := setup(t, profile())
			_, err := f.db.Exec(ddl)
			check(t, err)
			check(t, f.Close())
			if s, err := Open(f.path); err == nil {
				s.Close()
				t.Fatal("opened incompatible schema")
			}
		})
	}
}

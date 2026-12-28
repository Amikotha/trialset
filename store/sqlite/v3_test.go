package sqlite

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
)

func TestV2Migration(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"ledger", ""}, {"wrong definitions", "DROP INDEX one_response"},
		{"rollback", "UPDATE jobs SET attempt=4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "legacy.db")
			db, err := sql.Open("sqlite3", path)
			check(t, err)
			_, err = db.Exec(schemaV2 + fmt.Sprintf(`PRAGMA application_id=%d; PRAGMA user_version=2;
				INSERT INTO accounts VALUES('a','USD',100,10,3,0);
				INSERT INTO pools(id,concurrency,rpm,tpm) VALUES('p',1,10,100);
				INSERT INTO profiles VALUES(1,'p','1','a','p',10,'{}');
				INSERT INTO jobs VALUES('x',1,'x',1,'digest',10,'complete',1),('y',1,'y',1,'digest',10,'running',2);
				INSERT INTO attempts(job,number,pool,tokens,reserved,started,ended,outcome,response,cost) VALUES
				('x',1,'p',10,10,0,1,CAST('{"kind":"accepted","input_tokens":2,"output_tokens":1}' AS BLOB),'saved',3),
				('y',1,'p',10,10,2,3,CAST('{"kind":"limited"}' AS BLOB),NULL,0),
				('y',2,'p',10,10,4,NULL,NULL,NULL,NULL);`, applicationID) + tc.change)
			check(t, err)
			check(t, db.Close())
			if tc.change != "" {
				mustRefuse(t, OpenExisting, path)
				db, err := sql.Open("sqlite3", path)
				check(t, err)
				defer db.Close()
				var intact bool
				check(t, db.QueryRow(`SELECT user_version=2 AND NOT EXISTS (
					SELECT 1 FROM pragma_table_info('accounts') WHERE name='tokens') FROM pragma_user_version`).Scan(&intact))
				if !intact {
					t.Fatal("partial migration")
				}
				return
			}
			s, err := OpenExisting(path)
			check(t, err)
			check(t, s.Close())
			s = opened(t, path)
			var ok bool
			check(t, s.db.QueryRow(`SELECT user_version=3 AND held=10 AND settled=3 AND tokens=3
				AND (SELECT response FROM attempts WHERE job='x')='saved'
				AND (SELECT state='blocked' AND tries=2 FROM jobs WHERE id='y')
				FROM accounts,pragma_user_version`).Scan(&ok))
			if !ok {
				t.Fatal("migration changed ledger or failed to recover interrupted attempt")
			}
		})
	}
}

func TestModeAliasesAndFreeUsage(t *testing.T) {
	p := profile()
	f := setup(t, p)
	p.LimitMode = "reserve"
	check(t, f.Register(f.ctx, plan(t, "2", p)))
	p.Protocol, p.EndpointHash, p.ServedModel = ts.Echo, "", ""
	p.InputPrice, p.OutputPrice, p.Fee, p.Cap, p.LimitMode = 0, 0, 0, 0, "usage"
	f = setup(t, p)
	f.claim(0, 0, 1, "")
	check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, ts.Outcome{Kind: ts.Accepted, ServedModel: p.Model}, epoch))
	f.claim(1, 0, 1, "")
}

func TestUnknownPoolCooldown(t *testing.T) {
	p := profile()
	q := p
	q.ID = "b"
	f := setup(t, p, q)
	for i, out := range []ts.Outcome{
		{Kind: ts.Unknown, Code: "http_429", RetryAfter: 2 * time.Minute},
		{Kind: ts.Unknown, Code: "http_502"},
	} {
		offset := time.Duration(i) * 2 * time.Minute
		f.claim(i, offset, 1, "")
		check(t, f.Finish(f.ctx, f.m.Jobs[i].ID, 1, out, epoch.Add(offset)))
		f.reopen()
		f.claim(i, offset, 0, "blocked")
		if got := f.claim(i+1, offset, 0, "cooldown"); got.Until != epoch.Add(offset+max(out.RetryAfter, time.Minute)) {
			t.Fatal(got)
		}
	}
	f.balance(50, 0, false)
	f.claim(2, 3*time.Minute, 1, "")
}

func TestStageAccountBarrier(t *testing.T) {
	p, q, other := profile(), profile(), profile()
	q.ID, q.Pool, other.ID, other.Account = "b", "second", "c", "other"
	f := setup(t, p, q, other)
	job := f.m.Jobs[0].ID
	f.claim(0, 0, 1, "")
	out := answer()
	out.Finish = "stop"
	check(t, f.Stage(f.ctx, job, 1, out))
	if f.Stage(f.ctx, job, 1, answer()) == nil {
		t.Fatal("overwrote staged response")
	}
	if f.Finish(f.ctx, job, 1, ts.Outcome{Kind: ts.Limited}, epoch) == nil {
		t.Fatal("authorized a retry after a staged response")
	}
	f.claim(1, 0, 0, "processing")
	f.claim(2, 0, 1, "")
	f.claim(3, 0, 0, "processing")
	check(t, f.Finish(f.ctx, job, 1, out, epoch))
	f.claim(1, 0, 1, "")
	var saved string
	check(t, f.db.QueryRow(`SELECT CAST(staged AS TEXT)->>'$.finish' FROM attempts WHERE job=?`, job).Scan(&saved))
	if saved != "stop" {
		t.Fatal("lost staged response")
	}
	check(t, f.Stage(f.ctx, f.m.Jobs[1].ID, 1, out))
	f.reopen()
	if e := f.evidence(1); e.State != ts.Complete || e.Outcome.Limit != "processing_interrupted" || e.Cost == nil || *e.Cost != 5 {
		t.Fatal(e)
	}
}

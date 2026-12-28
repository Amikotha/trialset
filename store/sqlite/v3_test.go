package sqlite

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	ts "github.com/shanthropic/trialset"
)

func TestV2ReopensOnlyUnresolvedZeroChatUsage(t *testing.T) {
	for _, fee := range []int64{0, 1} {
		t.Run(fmt.Sprint(fee), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "legacy.db")
			db, err := sql.Open("sqlite3", path)
			check(t, err)
			p := profile()
			p.Fee = fee
			body, err := json.Marshal(p)
			check(t, err)
			_, err = db.Exec(schemaV2 + fmt.Sprintf(`PRAGMA application_id=%d; PRAGMA user_version=2;
				INSERT INTO accounts VALUES('shared','USD',10000,0,7+%d,0);
				INSERT INTO pools(id,concurrency,rpm,tpm) VALUES('shared',2,100,1000);
				INSERT INTO profiles VALUES(1,'a','1','shared','shared',10,'%s');
				INSERT INTO jobs VALUES('x',1,'x',1,'digest',25,'complete',1),('y',1,'y',1,'digest',25,'complete',1);
				INSERT INTO manifests VALUES('m','test','1',X'7B7D');
				INSERT INTO manifest_jobs VALUES('m',0,'x'),('m',1,'y');
				INSERT INTO attempts(job,number,pool,tokens,reserved,started,ended,outcome,response,cost) VALUES
				('x',1,'shared',10,25,0,1,CAST('{"kind":"accepted","input_tokens":0,"output_tokens":0}' AS BLOB),'saved',%d),
				('y',1,'shared',10,25,0,1,CAST('{"kind":"accepted","input_tokens":0,"output_tokens":0}' AS BLOB),'resolved',NULL);
				INSERT INTO resolutions VALUES('y',1,2,7,CAST('{"job_id":"y","attempt":1,"cost":7}' AS BLOB));`, applicationID, fee, body, fee))
			check(t, err)
			check(t, db.Close())
			f := &fixture{Store: opened(t, path), path: path, t: t, ctx: t.Context()}
			f.balance(25, 7, false)
			e, err := f.Progress(f.ctx, "x")
			check(t, err)
			if e.State != ts.Complete || e.Cost != nil || e.ResponseID != "saved" || *e.Outcome.InputTokens != 0 {
				t.Fatal(e)
			}
			check(t, f.Resolve(f.ctx, ts.Resolution{JobID: "x", Attempt: 1, Cost: new(int64(5)), Reason: "usage", Evidence: "receipt"}))
			f.reopen()
			f.balance(0, 12, false)
			var ok bool
			check(t, f.db.QueryRow(`SELECT legacy_cost=? AND cost IS NULL AND (SELECT legacy_cost IS NULL FROM attempts WHERE job='y')
				FROM attempts WHERE job='x'`, fee).Scan(&ok))
			if !ok {
				t.Fatal("incorrect historical charge")
			}
			rows, _, audit, err := f.AuditSnapshot(f.ctx, "m")
			check(t, err)
			x, y := audit.Attempts[0], audit.Attempts[1]
			if x.LegacyCost == nil || *x.LegacyCost != fee || x.Cost != nil || y.LegacyCost != nil || rows[0].Cost == nil || *rows[0].Cost != 5 {
				t.Fatal("audit confused legacy and reconciled charges")
			}
			history, err := json.Marshal(audit.Attempts)
			check(t, err)
			if bytes.Count(history, []byte(`"legacy_cost"`)) != 1 || !bytes.Contains(history, fmt.Appendf(nil, `"legacy_cost":%d`, fee)) {
				t.Fatal("attempt JSON must preserve a zero legacy charge and omit a missing one")
			}
		})
	}
}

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

func TestUsageLimits(t *testing.T) {
	p := profile()
	p.LimitMode, p.Cap = "usage", 5
	q := p
	q.ID = "b"
	f := setup(t, p, q)
	f.claim(0, 0, 1, "")
	f.claim(1, 0, 1, "")
	f.balance(50, 0, false)
	check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, answer(), epoch))
	f.claim(2, 0, 0, "budget")
	check(t, f.Finish(f.ctx, f.m.Jobs[1].ID, 1, answer(), epoch))
	f.reopen()
	f.balance(0, 10, false)
	f.claim(3, 0, 0, "budget")
	q.ID, q.LimitMode = "other", "reserve"
	if f.Register(f.ctx, plan(t, "2", q)) == nil {
		t.Fatal("changed mode on an existing account")
	}

	p.Cap, p.TokenLimit = 100, 2
	f = setup(t, p)
	f.claim(0, 0, 1, "")
	out := answer()
	out.InputTokens = new(int64)
	check(t, f.Finish(f.ctx, f.m.Jobs[0].ID, 1, out, epoch))
	f.reopen()
	f.balance(25, 0, false)
	f.claim(1, 0, 0, "unsettled")
	r := ts.Resolution{JobID: f.m.Jobs[0].ID, Attempt: 1, Cost: new(int64(5)), Reason: "usage", Evidence: "statement"}
	if f.Resolve(f.ctx, r) == nil {
		t.Fatal("missing usage released token hold")
	}
	r.Tokens = new(int64(2))
	check(t, f.Resolve(f.ctx, r))
	f.reopen()
	f.claim(1, 0, 0, "token limit")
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

func TestContinuedAttempts(t *testing.T) {
	f := setup(t, profile())
	c := f.m.Cases[0]
	c.FollowUps = []string{"next", "last"}
	cfg := f.m.Config
	cfg.Revision = "2"
	m, err := ts.Plan(cfg, []ts.Case{c})
	check(t, err)
	check(t, f.Register(f.ctx, m))
	f.m = m
	job := m.Jobs[0].ID
	out := answer()
	out.Kind, out.Next = ts.Continued, &ts.Continuation{Messages: []ts.Message{{Role: "user", Content: "next"}}}
	f.claim(0, 0, 1, "")
	check(t, f.Finish(f.ctx, job, 1, out, epoch))
	f.claim(0, 0, 2, "")
	check(t, f.Finish(f.ctx, job, 2, ts.Outcome{Kind: ts.Limited}, epoch))
	if f.claim(0, 0, 3, "").Try != 2 {
		t.Fatal("wrong retry number")
	}
	out.InputTokens, out.Next.Messages[0].Content = nil, "last"
	check(t, f.Finish(f.ctx, job, 3, out, epoch))
	f.reopen()
	f.claim(0, 0, 0, "blocked")
	r := ts.Resolution{JobID: job, Attempt: 3, Cost: new(int64(5)), Reason: "usage", Evidence: "statement", Retry: true, NoGeneration: true}
	if f.Resolve(f.ctx, r) == nil {
		t.Fatal("allowed replay of a continuation")
	}
	r.NoGeneration, r.Retry = false, false
	check(t, f.Resolve(f.ctx, r))
	f.reopen()
	if f.claim(0, 0, 4, "").Try != 1 || f.Finish(f.ctx, job, 4, out, epoch) == nil {
		t.Fatal("incorrect continuation limit")
	}
	check(t, f.Finish(f.ctx, job, 4, answer(), epoch))
	f.balance(0, 15, false)
	if e := f.evidence(0); e.State != ts.Complete || e.ResponseID == "" || len(e.Turns) != 2 {
		t.Fatal(e)
	}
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

func TestAuditedResume(t *testing.T) {
	p := profile()
	f := setup(t, p)
	f.claim(0, 0, 1, "")
	job := f.m.Jobs[0].ID
	check(t, f.Finish(f.ctx, job, 1, ts.Outcome{Kind: ts.Quarantined, Code: "model_mismatch"}, epoch))
	f.claim(1, 0, 0, "profile paused")
	if f.Resume(f.ctx, p.Account, p.ID, "fixed") == nil {
		t.Fatal("resumed before reconciliation")
	}
	check(t, f.Resolve(f.ctx, ts.Resolution{JobID: job, Attempt: 1, Cost: new(int64(5)), Reason: "usage", Evidence: "receipt"}))
	check(t, f.Resume(f.ctx, p.Account, p.ID, "fixed"))
	f.claim(1, 0, 1, "")
	check(t, f.Finish(f.ctx, f.m.Jobs[1].ID, 1, ts.Outcome{Kind: ts.Rejected, Code: "billing"}, epoch))
	check(t, f.Resume(f.ctx, p.Account, "", "paid"))
	f.reopen()
	f.claim(0, 0, 0, "blocked")
	f.claim(1, 0, 0, "blocked")
	var n int
	check(t, f.db.QueryRow(`SELECT count(*) FROM resumptions WHERE account=?`, p.Account).Scan(&n))
	if n != 2 {
		t.Fatal("missing resume history")
	}
}

func TestResumeManifestNamesakes(t *testing.T) {
	p := profile()
	f := setup(t, p)
	first := f.m
	p.Revision = "2"
	second := plan(t, "2", p)
	check(t, f.Register(f.ctx, second))
	for _, m := range []ts.Manifest{first, second} {
		f.m = m
		f.claim(0, 0, 1, "")
		check(t, f.Finish(f.ctx, m.Jobs[0].ID, 1, ts.Outcome{Kind: ts.Rejected}, epoch))
	}
	check(t, f.ResumeManifest(f.ctx, second.ID, p.Account, p.ID, "fixed"))
	if f.ResumeManifest(f.ctx, second.ID, p.Account, p.ID, "again") == nil || f.Resume(f.ctx, p.Account, p.ID, "ambiguous") == nil {
		t.Fatal("resumed a different revision")
	}
	f.m = first
	f.claim(1, 0, 0, "profile paused")
	f.m = second
	f.claim(1, 0, 1, "")
	check(t, f.Finish(f.ctx, second.Jobs[1].ID, 1, ts.Outcome{Kind: ts.Rejected, Code: "billing"}, epoch))
	if f.ResumeManifest(f.ctx, "unknown", p.Account, "", "paid") == nil {
		t.Fatal("resumed an account outside manifest")
	}
	check(t, f.ResumeManifest(f.ctx, second.ID, p.Account, "", "paid"))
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

func TestResolvePartialUsage(t *testing.T) {
	f := setup(t, profile())
	for i, out := range []ts.Outcome{{Kind: ts.Unknown, InputTokens: new(int64(3))}, {Kind: ts.Quarantined, OutputTokens: new(int64(3))}} {
		f.claim(i, 0, 1, "")
		job := f.m.Jobs[i].ID
		check(t, f.Finish(f.ctx, job, 1, out, epoch))
		r := ts.Resolution{JobID: job, Attempt: 1, Cost: new(int64(10)), NoGeneration: true, Retry: true, Reason: "usage", Evidence: "receipt"}
		if f.Resolve(f.ctx, r) == nil {
			t.Fatal("discarded partial usage")
		}
		r.NoGeneration, r.Retry, r.Tokens = false, false, new(int64(2))
		if f.Resolve(f.ctx, r) == nil {
			t.Fatal("undercounted partial usage")
		}
		r.Tokens = new(int64(3))
		check(t, f.Resolve(f.ctx, r))
	}
}

func TestCaseDispatchLimits(t *testing.T) {
	f := setup(t, profile())
	cfg, cases := f.m.Config, f.m.Cases
	cfg.Revision, cfg.Repeats = "2", 2
	cases[0].CostLimit, cases[1].TokenLimit = 9, 5
	cases[0].MaxTurns, cases[1].MaxTurns = 3, 3
	m, err := ts.Plan(cfg, cases)
	check(t, err)
	check(t, f.Register(f.ctx, m))
	f.m = m
	for _, i := range []int{0, 2} {
		job := m.Jobs[i].ID
		out := answer()
		out.Kind, out.Next = ts.Continued, &ts.Continuation{Messages: []ts.Message{{Role: "user", Content: "more"}}}
		f.claim(i, 0, 1, "")
		check(t, f.Finish(f.ctx, job, 1, out, epoch))
		f.claim(i, 0, 2, "")
		r := ts.Resolution{JobID: job, Attempt: 2, Cost: new(int64(4)), Reason: "usage", Evidence: "receipt"}
		if i == 0 {
			check(t, f.Finish(f.ctx, job, 2, ts.Outcome{Kind: ts.Unknown}, epoch))
			r.Retry, r.NoGeneration = true, true
		} else {
			out.OutputTokens = nil
			check(t, f.Finish(f.ctx, job, 2, out, epoch))
			if f.Resolve(f.ctx, r) == nil {
				t.Fatal("ignored case token limit")
			}
			r.Tokens = new(int64(3))
		}
		check(t, f.Resolve(f.ctx, r))
	}
	f.reopen()
	f.claim(0, 0, 0, "case cost limit")
	f.claim(2, 0, 0, "case token limit")
	f.claim(1, 0, 1, "")
	f.claim(3, 0, 1, "")
}

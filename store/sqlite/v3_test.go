package sqlite

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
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

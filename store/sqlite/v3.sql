ALTER TABLE accounts ADD COLUMN tokens INTEGER NOT NULL DEFAULT 0 CHECK (tokens >= 0);
ALTER TABLE accounts ADD COLUMN token_limit INTEGER NOT NULL DEFAULT 0 CHECK (token_limit >= 0);
ALTER TABLE accounts ADD COLUMN limit_mode TEXT NOT NULL DEFAULT '' CHECK (limit_mode IN ('','usage'));
ALTER TABLE pools ADD COLUMN failures INTEGER NOT NULL DEFAULT 0 CHECK (failures BETWEEN 0 AND 2);

ALTER TABLE jobs ADD COLUMN turn_limit INTEGER NOT NULL DEFAULT 0 CHECK (turn_limit BETWEEN 0 AND 64);
ALTER TABLE jobs ADD COLUMN case_cost_limit INTEGER NOT NULL DEFAULT 0 CHECK (case_cost_limit >= 0);
ALTER TABLE jobs ADD COLUMN case_token_limit INTEGER NOT NULL DEFAULT 0 CHECK (case_token_limit >= 0);
ALTER TABLE jobs ADD COLUMN turn INTEGER NOT NULL DEFAULT 1 CHECK (turn BETWEEN 1 AND max(1,turn_limit));
ALTER TABLE jobs ADD COLUMN tries INTEGER NOT NULL DEFAULT 0 CHECK (tries BETWEEN 0 AND 3);
UPDATE jobs SET tries=attempt WHERE attempt>0;

ALTER TABLE attempts ADD COLUMN actual_tokens INTEGER CHECK (actual_tokens >= 0);
ALTER TABLE attempts ADD COLUMN staged BLOB;
ALTER TABLE attempts ADD COLUMN legacy_cost INTEGER CHECK (legacy_cost >= 0);
CREATE INDEX processing ON attempts(job) WHERE ended IS NULL AND staged IS NOT NULL;
CREATE INDEX unpriced ON attempts(job,number) WHERE cost IS NULL AND ended IS NOT NULL;

-- v2 priced all-zero Chat usage at the fixed fee. Preserve that charge for
-- audit and reopen only the billing hold, leaving accepted answers intact.
UPDATE attempts AS t SET legacy_cost=t.cost,cost=NULL
FROM jobs j JOIN profiles p ON p.id=j.profile
WHERE j.id=t.job AND p.body->>'$.protocol'='openai-chat/v1'
    AND t.cost IN (0,p.body->>'$.fee') AND t.ended IS NOT NULL
    AND CAST(t.outcome AS TEXT)->>'$.kind'='accepted'
    AND coalesce(CAST(t.outcome AS TEXT)->>'$.input_tokens',0)=0
    AND coalesce(CAST(t.outcome AS TEXT)->>'$.output_tokens',0)=0
    AND coalesce(CAST(t.outcome AS TEXT)->>'$.total_tokens',0)=0
    AND NOT EXISTS (SELECT 1 FROM resolutions r WHERE r.job=t.job AND r.number=t.number);

UPDATE accounts SET held=held+old.reserved, settled=settled-old.cost FROM (
    SELECT p.account,sum(t.reserved) AS reserved,sum(t.legacy_cost) AS cost
    FROM attempts t JOIN jobs j ON j.id=t.job JOIN profiles p ON p.id=j.profile
    WHERE t.legacy_cost IS NOT NULL GROUP BY p.account
) AS old WHERE accounts.id=old.account;

-- Recover only reported usage. attempts.tokens is the rolling window weight.
WITH usage AS (
    SELECT job,number,CAST(outcome AS TEXT) AS body FROM attempts WHERE ended IS NOT NULL
), counts AS (
    SELECT job,number,body->>'$.kind' AS kind,body->>'$.code' AS code,
        body->>'$.input_tokens' AS i,body->>'$.output_tokens' AS o,body->>'$.total_tokens' AS n
    FROM usage
)
UPDATE attempts AS a SET actual_tokens=CASE
    WHEN kind IN ('not_sent','limited','rejected') OR EXISTS (
        SELECT 1 FROM resolutions r WHERE r.job=a.job AND r.number=a.number
        AND CAST(r.body AS TEXT)->>'$.no_generation'
    ) THEN 0
    WHEN code IS 'invalid_usage' THEN NULL
    WHEN n>0 THEN n
    WHEN i>=0 AND o>=0 AND i<=9223372036854775807-o THEN nullif(i+o,0)
END FROM counts c WHERE a.job=c.job AND a.number=c.number;

UPDATE accounts SET tokens=measured.total FROM (
    SELECT p.account,sum(t.actual_tokens) AS total FROM attempts t
    JOIN jobs j ON j.id=t.job JOIN profiles p ON p.id=j.profile
    WHERE t.actual_tokens IS NOT NULL GROUP BY p.account
) AS measured WHERE accounts.id=measured.account;

CREATE TABLE resumptions (
    id INTEGER PRIMARY KEY,
    account TEXT NOT NULL REFERENCES accounts,
    profile INTEGER REFERENCES profiles,
    recorded INTEGER NOT NULL,
    reason TEXT NOT NULL
) STRICT;

CREATE TABLE provenance (
    id INTEGER PRIMARY KEY,
    manifest TEXT NOT NULL REFERENCES manifests,
    body BLOB NOT NULL
) STRICT;
CREATE INDEX provenance_manifest ON provenance(manifest);

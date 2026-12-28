CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    currency TEXT NOT NULL,
    cap INTEGER NOT NULL CHECK (cap >= 0),
    held INTEGER NOT NULL DEFAULT 0 CHECK (held >= 0),
    settled INTEGER NOT NULL DEFAULT 0 CHECK (settled >= 0),
    paused INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0,1))
) STRICT;

CREATE TABLE pools (
    id TEXT PRIMARY KEY,
    concurrency INTEGER NOT NULL CHECK (concurrency > 0),
    rpm INTEGER NOT NULL CHECK (rpm > 0),
    tpm INTEGER NOT NULL CHECK (tpm > 0),
    cooldown INTEGER,
    as_of INTEGER,
    requests INTEGER NOT NULL DEFAULT 0 CHECK (requests BETWEEN 0 AND rpm),
    tokens INTEGER NOT NULL DEFAULT 0 CHECK (tokens BETWEEN 0 AND tpm)
) STRICT;

CREATE TABLE profiles (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    revision TEXT NOT NULL,
    account TEXT NOT NULL REFERENCES accounts,
    pool TEXT NOT NULL REFERENCES pools,
    tokens INTEGER NOT NULL CHECK (tokens > 0),
    body TEXT NOT NULL UNIQUE
) STRICT;

CREATE TABLE paused_profiles (
    profile INTEGER PRIMARY KEY REFERENCES profiles
) STRICT;

CREATE TABLE manifests (
    id TEXT PRIMARY KEY,
    experiment TEXT NOT NULL,
    revision TEXT NOT NULL,
    body BLOB NOT NULL,
    UNIQUE (experiment,revision)
) STRICT;

CREATE TABLE jobs (
    id TEXT PRIMARY KEY,
    profile INTEGER NOT NULL REFERENCES profiles,
    case_id TEXT NOT NULL,
    repeat INTEGER NOT NULL,
    digest TEXT NOT NULL,
    reserve INTEGER NOT NULL CHECK (reserve >= 0),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','running','blocked','complete')),
    attempt INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0)
) STRICT;

CREATE TABLE manifest_jobs (
    manifest TEXT NOT NULL REFERENCES manifests,
    position INTEGER NOT NULL,
    job TEXT NOT NULL REFERENCES jobs,
    PRIMARY KEY (manifest,position),
    UNIQUE (manifest,job)
) STRICT;

CREATE TABLE attempts (
    job TEXT NOT NULL REFERENCES jobs,
    number INTEGER NOT NULL CHECK (number > 0),
    pool TEXT NOT NULL REFERENCES pools,
    tokens INTEGER NOT NULL CHECK (tokens > 0),
    reserved INTEGER NOT NULL CHECK (reserved >= 0),
    started INTEGER NOT NULL,
    ended INTEGER,
    outcome BLOB,
    retry_ns INTEGER,
    response TEXT UNIQUE,
    cost INTEGER CHECK (cost >= 0),
    PRIMARY KEY (job,number),
    CHECK ((ended IS NULL) = (outcome IS NULL))
) STRICT;

CREATE UNIQUE INDEX one_running ON attempts(job) WHERE ended IS NULL;
CREATE UNIQUE INDEX one_response ON attempts(job) WHERE response IS NOT NULL;
CREATE INDEX running_pool ON attempts(pool) WHERE ended IS NULL;
CREATE INDEX starts ON attempts(pool,started,tokens);

CREATE TABLE resolutions (
    job TEXT NOT NULL,
    number INTEGER NOT NULL,
    recorded INTEGER NOT NULL,
    cost INTEGER NOT NULL CHECK (cost >= 0),
    body BLOB NOT NULL,
    PRIMARY KEY (job,number),
    FOREIGN KEY (job,number) REFERENCES attempts
) STRICT;

CREATE TABLE grades (
    response TEXT NOT NULL REFERENCES attempts(response),
    scorer TEXT NOT NULL,
    key_revision TEXT NOT NULL,
    revision TEXT NOT NULL,
    body BLOB NOT NULL,
    PRIMARY KEY (response,scorer,key_revision,revision)
) STRICT;

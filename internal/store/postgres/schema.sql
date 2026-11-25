-- SprintFoundry controller schema. Every statement must be safe to run again.

CREATE TABLE IF NOT EXISTS sf_effects (
    key          text        PRIMARY KEY,
    kind         text        NOT NULL,
    done         boolean     NOT NULL DEFAULT false,
    result       bytea,
    created_at   timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz
);

CREATE INDEX IF NOT EXISTS sf_effects_open ON sf_effects (key) WHERE NOT done;

-- Frozen inputs (criteria, check suite, run spec), addressed by their digest.
CREATE TABLE IF NOT EXISTS sf_inputs (
    digest     text        PRIMARY KEY,
    kind       text        NOT NULL,
    content    bytea       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS sf_runs (
    id              text        PRIMARY KEY,
    seq             bigserial   NOT NULL,
    repository      text        NOT NULL,
    criteria_digest text        NOT NULL REFERENCES sf_inputs (digest),
    suite_digest    text        NOT NULL REFERENCES sf_inputs (digest),
    runspec_digest  text        NOT NULL REFERENCES sf_inputs (digest),
    created_at      timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE sf_runs ADD COLUMN IF NOT EXISTS seq bigserial NOT NULL;
-- builder, pull-request or release. Pull request checks supersede nothing.
ALTER TABLE sf_runs ADD COLUMN IF NOT EXISTS kind text NOT NULL DEFAULT 'builder';

CREATE INDEX IF NOT EXISTS sf_runs_by_criteria ON sf_runs (repository, criteria_digest, seq);

-- One row per evaluation. Evidence is superseded once a newer run exists for
-- the same repository and criteria. That is worked out when evidence is read,
-- so it also covers evidence an older run stores after a newer run began.
CREATE TABLE IF NOT EXISTS sf_evidence (
    digest          text        PRIMARY KEY,
    seq             bigserial   NOT NULL,
    run_id          text        NOT NULL REFERENCES sf_runs (id),
    round           integer     NOT NULL,
    repository      text        NOT NULL,
    image_digest    text        NOT NULL,
    digest_kind     text        NOT NULL,
    criteria_digest text        NOT NULL,
    suite_digest    text        NOT NULL,
    runspec_digest  text        NOT NULL,
    purpose         text        NOT NULL,
    outcome         text        NOT NULL,
    review_required text        NOT NULL DEFAULT '',
    review_approved_by text     NOT NULL DEFAULT '',
    envelope        bytea       NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE sf_evidence ADD COLUMN IF NOT EXISTS seq bigserial NOT NULL;
ALTER TABLE sf_evidence ADD COLUMN IF NOT EXISTS check_kind text NOT NULL DEFAULT 'builder';

CREATE INDEX IF NOT EXISTS sf_evidence_by_image ON sf_evidence (repository, image_digest, seq DESC);

CREATE TABLE IF NOT EXISTS sf_decisions (
    digest          text        PRIMARY KEY,
    evidence_digest text        NOT NULL REFERENCES sf_evidence (digest),
    envelope        bytea       NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now()
);

-- Evaluations are counted per repository and criteria digest, not per run, so
-- a builder cannot learn the suite, or retry until it passes by luck, by
-- starting new runs.
CREATE TABLE IF NOT EXISTS sf_evaluations (
    repository      text    NOT NULL,
    criteria_digest text    NOT NULL,
    used            integer NOT NULL DEFAULT 0,
    PRIMARY KEY (repository, criteria_digest)
);

-- Inputs registered for a repository by its operator. Pull request checks
-- use these; nothing in the repository itself can change them.
CREATE TABLE IF NOT EXISTS sf_registrations (
    repository      text        PRIMARY KEY,
    criteria_digest text        NOT NULL REFERENCES sf_inputs (digest),
    suite_digest    text        NOT NULL REFERENCES sf_inputs (digest),
    runspec_digest  text        NOT NULL REFERENCES sf_inputs (digest),
    registered_at   timestamptz NOT NULL DEFAULT now()
);
-- The branch pull requests must target and release checks must be on.
-- Empty means the repository's default branch.
ALTER TABLE sf_registrations ADD COLUMN IF NOT EXISTS branch text NOT NULL DEFAULT '';

-- Jobs approved by the operator (design 0009). A job is leased by one
-- controller at a time; a lease that runs out lets another controller go on.
CREATE TABLE IF NOT EXISTS sf_jobs (
    id              text        PRIMARY KEY,
    seq             bigserial   NOT NULL,
    repository      text        NOT NULL,
    issue           integer     NOT NULL,
    base            text        NOT NULL,
    base_branch     text        NOT NULL,
    criteria_digest text        NOT NULL REFERENCES sf_inputs (digest),
    suite_digest    text        NOT NULL REFERENCES sf_inputs (digest),
    runspec_digest  text        NOT NULL REFERENCES sf_inputs (digest),
    state           text        NOT NULL DEFAULT 'queued',
    reason          text        NOT NULL DEFAULT '',
    pull_request    integer     NOT NULL DEFAULT 0,
    lease_owner     text        NOT NULL DEFAULT '',
    lease_until     timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (repository, issue, criteria_digest)
);

-- claims counts how often a controller took the job up; failures how often a
-- run of it ended in an error. Both bound how long a job that cannot finish
-- keeps coming back before a person is asked.
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS claims integer NOT NULL DEFAULT 0;
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS failures integer NOT NULL DEFAULT 0;
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS last_error text NOT NULL DEFAULT '';
-- A passing change is pushed only once a person approved publishing it, or
-- when the controller runs with auto-publish. Until then the job waits in
-- 'awaiting_publish', which no controller claims.
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS publish_approved boolean NOT NULL DEFAULT false;

CREATE INDEX IF NOT EXISTS sf_jobs_open ON sf_jobs (seq) WHERE state IN ('queued', 'running');

-- Where a job's issue lives (design 0010): 'github' with the issue number,
-- or 'linear' with the identifier in issue_key and issue = 0. issue_title is
-- the issue's title when it was approved.
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS source text NOT NULL DEFAULT 'github';
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS issue_key text NOT NULL DEFAULT '';
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS issue_title text NOT NULL DEFAULT '';
-- issue_uid is Linear's own ID for the issue, which stays the same when the
-- issue moves to another team and its identifier changes. A job is unique
-- per issue and criteria: by number for GitHub, by issue_uid for Linear.
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS issue_uid text NOT NULL DEFAULT '';
ALTER TABLE sf_jobs DROP CONSTRAINT IF EXISTS sf_jobs_repository_issue_criteria_digest_key;
DROP INDEX IF EXISTS sf_jobs_issue_criteria;
CREATE UNIQUE INDEX IF NOT EXISTS sf_jobs_issue_uid_criteria ON sf_jobs (repository, source, issue, issue_uid, criteria_digest);

-- One row per builder round of a job. A row exists only once its evaluation
-- has been taken from the allowance, in the same transaction, so a crash can
-- neither skip nor repeat that. Every builder attempt in a round (a second
-- one only after a crash) reserves its model requests first.
CREATE TABLE IF NOT EXISTS sf_rounds (
    job_id          text        NOT NULL REFERENCES sf_jobs (id),
    number          integer     NOT NULL,
    attempts        integer     NOT NULL DEFAULT 0,
    requests        integer     NOT NULL DEFAULT 0,
    patch           bytea,
    tested_tree     text        NOT NULL DEFAULT '',
    summary         text        NOT NULL DEFAULT '',
    changed_at      timestamptz,
    commit_id       text        NOT NULL DEFAULT '',
    evidence_digest text        NOT NULL DEFAULT '',
    outcome         text        NOT NULL DEFAULT '',
    stop_reason     text        NOT NULL DEFAULT '',
    feedback        jsonb,
    PRIMARY KEY (job_id, number)
);

-- The pull request title and body the builder wrote with its change, cleaned
-- by the controller and stored with the patch (design 0010). An empty title
-- is a round stored before builders wrote one.
ALTER TABLE sf_rounds ADD COLUMN IF NOT EXISTS pr_title text NOT NULL DEFAULT '';
ALTER TABLE sf_rounds ADD COLUMN IF NOT EXISTS pr_body text NOT NULL DEFAULT '';

-- Model requests reserved per repository and criteria digest, across jobs.
CREATE TABLE IF NOT EXISTS sf_spend (
    repository      text    NOT NULL,
    criteria_digest text    NOT NULL,
    reserved        integer NOT NULL DEFAULT 0,
    PRIMARY KEY (repository, criteria_digest)
);

-- The digest of the issue text a job's criteria were drafted from. When set,
-- the evaluation allowance and the request cap are keyed by it instead of by
-- the criteria digest. The frozen skill lists of the two roles are digests of
-- stored skill-list inputs; empty means none.
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS issue_digest text NOT NULL DEFAULT '';
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS builder_skills text NOT NULL DEFAULT '';
ALTER TABLE sf_jobs ADD COLUMN IF NOT EXISTS reviewer_skills text NOT NULL DEFAULT '';

-- Registered skills. An empty repository means the whole organisation.
CREATE TABLE IF NOT EXISTS sf_skills (
    role       text        NOT NULL,
    repository text        NOT NULL DEFAULT '',
    name       text        NOT NULL,
    digest     text        NOT NULL REFERENCES sf_inputs (digest),
    added_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (role, repository, name)
);

-- Drafts of a check suite and interface notes, stored by their approval
-- digest when a person is shown them, so that the second `approve` approves
-- exactly what was shown, on the base commit it was drafted against (design
-- 0011). The baseline is what the draft did on the unchanged application, as
-- shown; like the rationale, no approval depends on it. A draft is not a job.
CREATE TABLE IF NOT EXISTS sf_drafts (
    digest          text        PRIMARY KEY,
    repository      text        NOT NULL,
    source          text        NOT NULL,
    issue_ref       text        NOT NULL,
    issue_digest    text        NOT NULL,
    base            text        NOT NULL,
    base_branch     text        NOT NULL,
    criteria_digest text        NOT NULL REFERENCES sf_inputs (digest),
    suite_digest    text        NOT NULL REFERENCES sf_inputs (digest),
    interface       text        NOT NULL DEFAULT '',
    rationale       text        NOT NULL DEFAULT '',
    builder_skills  text        NOT NULL DEFAULT '',
    reviewer_skills text        NOT NULL DEFAULT '',
    baseline        jsonb       NOT NULL DEFAULT '[]',
    created_at      timestamptz NOT NULL DEFAULT now()
);
-- The run spec a draft was made and run against. A job approved from the
-- draft uses it, so its checks were baselined under the spec they run under.
ALTER TABLE sf_drafts ADD COLUMN IF NOT EXISTS runspec_digest text NOT NULL DEFAULT '';
-- Linear's own ID for the issue of a draft, which stays the same when the
-- issue's identifier changes; empty for a GitHub issue.
ALTER TABLE sf_drafts ADD COLUMN IF NOT EXISTS issue_uid text NOT NULL DEFAULT '';

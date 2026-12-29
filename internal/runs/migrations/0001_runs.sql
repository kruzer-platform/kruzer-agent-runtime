-- One row per run: the queue, and the history (phase 2 plan, Q1). Never deleted.
CREATE TABLE runs (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    agent          text NOT NULL,
    trigger        text NOT NULL,
    requester      text NOT NULL,
    repo           text NOT NULL,
    request        text NOT NULL,
    status         text NOT NULL DEFAULT 'queued'
                   CHECK (status IN ('queued', 'running', 'question', 'completed', 'incomplete', 'failed')),
    reason         text,
    branch         text,
    pr_url         text,
    head_sha       text,
    fix_rounds     integer NOT NULL DEFAULT 0,
    cost_usd       numeric(12, 6),
    slack_channel  text,
    slack_thread   text,
    created_at     timestamptz NOT NULL DEFAULT now(),
    started_at     timestamptz,
    finished_at    timestamptz
);
CREATE INDEX runs_open ON runs (created_at) WHERE status IN ('queued', 'running');

-- One row per Job. A run has more than one after a relaunch, an answer or a fix round.
CREATE TABLE executions (
    run_id       uuid NOT NULL REFERENCES runs (id),
    number       integer NOT NULL CHECK (number >= 1),
    cause        text NOT NULL CHECK (cause IN ('request', 'relaunch', 'answer', 'fix')),
    status       text NOT NULL DEFAULT 'running'
                 CHECK (status IN ('running', 'question', 'completed', 'incomplete', 'failed')),
    reason       text,
    started_at   timestamptz NOT NULL DEFAULT now(),
    finished_at  timestamptz,
    PRIMARY KEY (run_id, number)
);
-- A run never has two executions at once.
CREATE UNIQUE INDEX executions_running ON executions (run_id) WHERE status = 'running';

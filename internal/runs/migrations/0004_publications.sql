-- What a run has to publish, or to follow until its CI ends. A row lives only while its run does:
-- whatever closes the run deletes it, so no patch outlasts its run.
CREATE TABLE publications (
    run_id     uuid PRIMARY KEY REFERENCES runs (id),
    -- The execution whose result this is.
    execution  integer NOT NULL,
    state      text NOT NULL CHECK (state IN ('publish', 'watch', 'fix')),
    -- Untrusted, and not looked at yet: they go as soon as they are published or refused.
    patch      bytea,
    summary    text,
    -- What the CI said, for the fix round.
    logs       jsonb,
    attempts   integer NOT NULL DEFAULT 0,
    -- Attempts in a row that never said how they ended: the process ended before.
    unfinished integer NOT NULL DEFAULT 0,
    next_at    timestamptz NOT NULL DEFAULT now(),
    -- Then it is given up.
    deadline   timestamptz NOT NULL,
    CHECK ((state = 'publish') = (patch IS NOT NULL)),
    CHECK ((state = 'publish') = (summary IS NOT NULL)),
    CHECK ((state = 'fix') = (logs IS NOT NULL))
);

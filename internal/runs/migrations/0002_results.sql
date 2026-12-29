-- What the results' port needs to know about an execution, also after a restart.
ALTER TABLE executions
    -- SHA-256 of its result token. The token itself is only in the execution's Secret.
    ADD COLUMN token_hash    bytea UNIQUE,
    -- What its task said: the commit a patch applies on, and what it had to produce.
    ADD COLUMN base_commit   text,
    ADD COLUMN output        text CHECK (output IN ('patch', 'review')),
    ADD COLUMN transcript_at timestamptz,
    -- True if its own result closed it, and not the runtime.
    ADD COLUMN answered      boolean NOT NULL DEFAULT false;

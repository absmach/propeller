-- +migrate Up
CREATE TABLE execution_receipts (
    tenant TEXT NOT NULL,
    receipt_id UUID NOT NULL DEFAULT gen_random_uuid(),
    source_type TEXT NOT NULL,
    binding TEXT NOT NULL,
    channel TEXT NOT NULL,
    event_id TEXT NOT NULL,
    actor TEXT NOT NULL,
    event_time TIMESTAMPTZ NOT NULL,
    trace_id TEXT NOT NULL,
    payload_digest BYTEA NOT NULL CHECK (octet_length(payload_digest) = 32),
    payload BYTEA NOT NULL,
    accepted_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    open_runs INTEGER NOT NULL DEFAULT 0 CHECK (open_runs >= 0),
    purge_after TIMESTAMPTZ DEFAULT (clock_timestamp() + interval '720 hours'),
    PRIMARY KEY (tenant, receipt_id),
    UNIQUE (tenant, source_type, binding, channel, event_id),
    CHECK ((open_runs = 0) = (purge_after IS NOT NULL))
);

CREATE INDEX execution_receipts_cleanup ON execution_receipts (tenant, purge_after, receipt_id)
    WHERE purge_after IS NOT NULL;

CREATE TABLE execution_runs (
    tenant TEXT NOT NULL,
    run_id UUID NOT NULL DEFAULT gen_random_uuid(),
    receipt_id UUID NOT NULL,
    trigger_id TEXT NOT NULL,
    revision BIGINT NOT NULL,
    principal TEXT NOT NULL,
    arguments BYTEA NOT NULL,
    result BYTEA,
    state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN
        ('queued','running','applying','succeeded','retryable','failed','canceled','uncertain')),
    generation BIGINT NOT NULL DEFAULT 0 CHECK (generation >= 0),
    tries INTEGER NOT NULL DEFAULT 0 CHECK (tries >= 0),
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    due_at TIMESTAMPTZ DEFAULT clock_timestamp(),
    lease_until TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    PRIMARY KEY (tenant, run_id),
    UNIQUE (tenant, receipt_id, trigger_id),
    FOREIGN KEY (tenant, receipt_id) REFERENCES execution_receipts ON DELETE CASCADE,
    FOREIGN KEY (tenant, trigger_id, revision) REFERENCES execution_trigger_versions,
    CHECK ((finished_at IS NOT NULL) = (state IN ('succeeded','failed','canceled'))),
    CHECK ((due_at IS NOT NULL) = (state IN ('queued','retryable') OR
        (state = 'applying' AND lease_until IS NULL))),
    CHECK (lease_until IS NULL OR state IN ('running','applying')),
    CHECK (state <> 'running' OR (lease_until IS NOT NULL AND result IS NULL)),
    CHECK (state NOT IN ('applying','uncertain','succeeded') OR result IS NOT NULL)
);

CREATE INDEX execution_runs_due ON execution_runs (tenant, due_at, run_id) WHERE due_at IS NOT NULL;
CREATE INDEX execution_runs_expiry ON execution_runs (tenant, lease_until, run_id) WHERE lease_until IS NOT NULL;
CREATE INDEX execution_runs_history ON execution_runs (tenant, created_at DESC, run_id DESC);
CREATE INDEX execution_runs_by_trigger ON execution_runs (tenant, trigger_id, created_at DESC, run_id DESC);
CREATE INDEX execution_runs_by_state ON execution_runs (tenant, state, created_at DESC, run_id DESC);

CREATE TABLE execution_attempts (
    tenant TEXT NOT NULL,
    run_id UUID NOT NULL,
    generation BIGINT NOT NULL CHECK (generation > 0),
    attempt_id UUID NOT NULL DEFAULT gen_random_uuid(),
    stage TEXT NOT NULL CHECK (stage IN ('compute','apply')),
    started_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    lease_until TIMESTAMPTZ NOT NULL,
    worker_id TEXT NOT NULL DEFAULT '',
    dispatched_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    outcome TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (tenant, run_id, generation),
    UNIQUE (tenant, attempt_id),
    FOREIGN KEY (tenant, run_id) REFERENCES execution_runs ON DELETE CASCADE,
    CHECK ((finished_at IS NULL) = (outcome = '')),
    CHECK (stage <> 'compute' OR (worker_id = '') = (dispatched_at IS NULL))
);

-- v1 selects at most one approved output per run. The key survives every
-- executor handoff and is independent of the attempt and lease generation.
CREATE TABLE execution_actions (
    tenant TEXT NOT NULL,
    run_id UUID NOT NULL,
    action_key UUID NOT NULL DEFAULT gen_random_uuid(),
    template TEXT NOT NULL,
    output_id TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN
        ('pending','sending','confirmed','failed','canceled','uncertain')),
    PRIMARY KEY (tenant, run_id),
    UNIQUE (tenant, action_key),
    FOREIGN KEY (tenant, run_id) REFERENCES execution_runs ON DELETE CASCADE
);

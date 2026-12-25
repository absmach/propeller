-- +migrate Up
CREATE TABLE execution_functions (
    tenant TEXT NOT NULL,
    version TEXT NOT NULL,
    manifest JSONB NOT NULL,
    PRIMARY KEY (tenant, version),
    CHECK ((manifest->>'id' = version) IS TRUE)
);

-- Only verified changes after insertion, never the snapshot itself. Run
-- storage can reference this key even when the trigger has been retired.
CREATE TABLE execution_trigger_versions (
    tenant TEXT NOT NULL,
    trigger_id TEXT NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    function_version TEXT NOT NULL,
    task_id TEXT NOT NULL,
    definition JSON NOT NULL,
    verified BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (tenant, trigger_id, revision),
    FOREIGN KEY (tenant, function_version) REFERENCES execution_functions (tenant, version),
    CHECK ((definition->>'tenant' = tenant AND definition->>'triggerId' = trigger_id
        AND (definition->>'revision')::BIGINT = revision
        AND definition->>'functionVersion' = function_version) IS TRUE)
);

CREATE TABLE execution_triggers (
    tenant TEXT NOT NULL,
    trigger_id TEXT NOT NULL,
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    latest_revision BIGINT NOT NULL,
    desired_revision BIGINT NOT NULL,
    active_revision BIGINT,
    lifecycle TEXT NOT NULL DEFAULT 'draft' CHECK (lifecycle IN ('draft', 'active', 'paused', 'retired')),
    activation TEXT NOT NULL DEFAULT 'draft' CHECK (activation IN ('draft', 'pending', 'failed', 'ready')),
    pending_generation BIGINT,
    failure TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (tenant, trigger_id),
    CHECK (desired_revision <= latest_revision AND active_revision <= latest_revision),
    CHECK (lifecycle <> 'active' OR active_revision IS NOT NULL),
    CHECK ((activation = 'pending') = (pending_generation IS NOT NULL)),
    CHECK ((activation = 'failed') = (failure <> '')),
    FOREIGN KEY (tenant, trigger_id, latest_revision)
        REFERENCES execution_trigger_versions (tenant, trigger_id, revision) DEFERRABLE INITIALLY DEFERRED,
    FOREIGN KEY (tenant, trigger_id, desired_revision)
        REFERENCES execution_trigger_versions (tenant, trigger_id, revision) DEFERRABLE INITIALLY DEFERRED,
    FOREIGN KEY (tenant, trigger_id, active_revision)
        REFERENCES execution_trigger_versions (tenant, trigger_id, revision)
);

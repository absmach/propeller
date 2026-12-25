-- +migrate Up
-- Record the cutoff in the lifecycle transaction even when all scheduler
-- loops are offline or an older Manager handles the resume.
ALTER TABLE execution_triggers ADD COLUMN resumed_at TIMESTAMPTZ;

-- +migrate StatementBegin
CREATE FUNCTION execution_mark_resume() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.resumed_at := clock_timestamp();
    RETURN NEW;
END;
$$;
-- +migrate StatementEnd

CREATE TRIGGER execution_resume BEFORE UPDATE OF lifecycle ON execution_triggers
    FOR EACH ROW WHEN (OLD.lifecycle = 'paused' AND NEW.lifecycle = 'active')
    EXECUTE FUNCTION execution_mark_resume();

-- The approved schedule source binding is the schedule ID. The registry owns
-- enablement, including the dispatch and action fences for existing runs.
CREATE TABLE execution_schedules (
    tenant TEXT NOT NULL,
    schedule_id TEXT NOT NULL,
    trigger_id TEXT NOT NULL,
    revision BIGINT NOT NULL,
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    actor TEXT NOT NULL,
    principal TEXT NOT NULL,
    zone TEXT NOT NULL,
    recurrence TEXT NOT NULL,
    policy TEXT NOT NULL CHECK (policy IN ('skip', 'once', 'bounded')),
    catch_up_limit INTEGER NOT NULL,
    window_seconds BIGINT NOT NULL CHECK (window_seconds >= 0),
    evaluated_at TIMESTAMPTZ NOT NULL,
    next_due TIMESTAMPTZ NOT NULL CHECK (next_due > evaluated_at),
    retry_at TIMESTAMPTZ CHECK (retry_at > next_due),
    blocked_reason TEXT NOT NULL DEFAULT '' CHECK (blocked_reason IN ('', 'invalid_schedule', 'retired')),
    blocked_at TIMESTAMPTZ CHECK (blocked_at >= next_due),
    CHECK (blocked_at IS NULL OR retry_at IS NULL),
    CHECK ((blocked_reason = '') = (blocked_at IS NULL)),
    PRIMARY KEY (tenant, schedule_id),
    FOREIGN KEY (tenant, trigger_id, revision) REFERENCES execution_trigger_versions,
    CHECK (CASE WHEN policy = 'bounded' THEN catch_up_limit BETWEEN 1 AND 16 ELSE catch_up_limit = 0 END)
);

-- Keep the original deadline as evidence without consuming a due-list slot.
-- Order retries by eligibility, preserving next_due as the intended instant.
CREATE INDEX execution_schedules_due ON execution_schedules (tenant, (COALESCE(retry_at, next_due)), schedule_id)
    WHERE blocked_at IS NULL;
CREATE INDEX execution_schedules_blocked ON execution_schedules (tenant, blocked_at, schedule_id)
    WHERE blocked_at IS NOT NULL;

-- Small permanent watermarks independent of receipt payload retention. An
-- edit, rollback or cleanup cannot make an accepted UTC instant new again.
CREATE TABLE execution_occurrences (
    tenant TEXT NOT NULL,
    schedule_id TEXT NOT NULL,
    intended_at TIMESTAMPTZ NOT NULL,
    generation BIGINT NOT NULL,
    revision BIGINT NOT NULL,
    PRIMARY KEY (tenant, schedule_id, intended_at),
    FOREIGN KEY (tenant, schedule_id) REFERENCES execution_schedules
);

-- One interval can account for arbitrarily many missed occurrences.
CREATE TABLE execution_schedule_gaps (
    tenant TEXT NOT NULL,
    schedule_id TEXT NOT NULL,
    generation BIGINT NOT NULL,
    revision BIGINT NOT NULL,
    gap_start TIMESTAMPTZ NOT NULL,
    gap_end TIMESTAMPTZ NOT NULL CHECK (gap_end > gap_start),
    reason TEXT NOT NULL CHECK (reason IN ('skip', 'older', 'inactive', 'superseded', 'denied', 'edited', 'invalid_schedule')),
    PRIMARY KEY (tenant, schedule_id, gap_start),
    FOREIGN KEY (tenant, schedule_id) REFERENCES execution_schedules
);

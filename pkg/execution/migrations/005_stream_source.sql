-- +migrate Up
-- Every publisher of the active pointer (including other Managers) invalidates
-- the local source index in the same transaction as the pointer change.
CREATE TABLE execution_stream_epochs (
    tenant TEXT PRIMARY KEY,
    epoch BIGINT NOT NULL,
    refresh BIGINT NOT NULL
);

-- +migrate StatementBegin
CREATE FUNCTION execution_stream_invalidate() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    prior TIMESTAMPTZ;
    deadline TIMESTAMPTZ;
    invalidate BIGINT := 1;
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.active_revision IS NOT DISTINCT FROM NEW.active_revision
        AND OLD.lifecycle = NEW.lifecycle THEN
        -- The registry-only installation has no atom_until column. Ignore
        -- draft edits. An extension of an unexpired lease refreshes cached
        -- deadlines but does not invalidate an authorized selection.
        prior := (to_jsonb(OLD)->>'atom_until')::timestamptz;
        deadline := (to_jsonb(NEW)->>'atom_until')::timestamptz;
        IF prior IS NOT DISTINCT FROM deadline THEN
            RETURN NEW;
        END IF;
        IF prior > clock_timestamp() AND deadline > prior THEN
            invalidate := 0;
        END IF;
    END IF;
    INSERT INTO execution_stream_epochs (tenant, epoch, refresh) VALUES (NEW.tenant, invalidate, 1)
        ON CONFLICT (tenant) DO UPDATE SET epoch = execution_stream_epochs.epoch + invalidate,
            refresh = execution_stream_epochs.refresh + 1;
    RETURN NEW;
END;
$$;
-- +migrate StatementEnd

CREATE TRIGGER execution_stream_change AFTER INSERT OR UPDATE ON execution_triggers
    FOR EACH ROW EXECUTE FUNCTION execution_stream_invalidate();

CREATE TABLE execution_stream_positions (
    tenant TEXT NOT NULL,
    binding TEXT NOT NULL,
    channel TEXT NOT NULL,
    group_name TEXT NOT NULL,
    stream_id TEXT NOT NULL,
    queue_name TEXT NOT NULL,
    subtopic TEXT NOT NULL,
    state_key TEXT NOT NULL,
    start_offset BIGINT NOT NULL CHECK (start_offset >= 0),
    next_offset BIGINT NOT NULL CHECK (next_offset >= start_offset),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant, binding, channel, group_name),
    UNIQUE (stream_id, queue_name, group_name)
);

-- Unrelated inputs and poison messages have no execution receipt. Keep only
-- the consuming route, offset and fixed reason code, never the body or headers.
CREATE TABLE execution_stream_rejections (
    tenant TEXT NOT NULL,
    binding TEXT NOT NULL,
    channel TEXT NOT NULL,
    group_name TEXT NOT NULL,
    stream_offset BIGINT NOT NULL,
    reason TEXT NOT NULL CHECK (reason IN ('route','origin','metadata','size','payload')),
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant, binding, channel, group_name, stream_offset),
    FOREIGN KEY (tenant, binding, channel, group_name) REFERENCES execution_stream_positions
);

CREATE TABLE execution_stream_origins (
    tenant TEXT NOT NULL,
    receipt_id UUID NOT NULL,
    stream_id TEXT NOT NULL,
    queue_name TEXT NOT NULL,
    stream_offset BIGINT NOT NULL,
    subtopic TEXT NOT NULL,
    protocol TEXT NOT NULL,
    trace_parent TEXT NOT NULL,
    max_pending INTEGER NOT NULL CHECK (max_pending BETWEEN 1 AND 10000),
    state_key TEXT NOT NULL,
    PRIMARY KEY (tenant, receipt_id),
    FOREIGN KEY (tenant, receipt_id) REFERENCES execution_receipts ON DELETE CASCADE
);

CREATE INDEX execution_stream_open ON execution_receipts (tenant, receipt_id)
    WHERE source_type = 'stream' AND open_runs > 0;

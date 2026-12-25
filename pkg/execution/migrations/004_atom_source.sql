-- +migrate Up
-- NULL is an ordinary registry entry. A finite lease or -infinity is
-- source-owned, independently of the operator's lifecycle.
ALTER TABLE execution_triggers ADD COLUMN atom_until TIMESTAMPTZ;

CREATE TABLE execution_atom_bindings (
    tenant TEXT NOT NULL,
    trigger_id TEXT NOT NULL,
    binding TEXT NOT NULL,
    model TEXT NOT NULL,
    key_field TEXT NOT NULL,
    record_id UUID,
    CHECK (key_field <> '' OR record_id IS NOT NULL),
    generation BIGINT NOT NULL DEFAULT 0,
    desired_revision BIGINT NOT NULL DEFAULT 0,
    failure TEXT NOT NULL DEFAULT 'unavailable',
    PRIMARY KEY (tenant, trigger_id),
    UNIQUE (tenant, model, record_id)
);

-- Reserve the key even before the first valid publication. Serialize a
-- racing manual insert with registration. Source publication writes ready
-- versions directly. Manual Save and Activate receive the normal conflict.
-- +migrate StatementBegin
CREATE FUNCTION execution_guard_atom() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.activation IN ('draft', 'pending') THEN
        IF TG_OP = 'INSERT' THEN
            PERFORM pg_advisory_xact_lock(hashtextextended(NEW.tenant || '/' || NEW.trigger_id, 0));
        END IF;
        IF NEW.atom_until IS NOT NULL OR EXISTS (
            SELECT FROM execution_atom_bindings WHERE tenant=NEW.tenant AND trigger_id=NEW.trigger_id
        ) THEN
            RETURN NULL;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
-- +migrate StatementEnd

CREATE TRIGGER execution_guard_atom BEFORE INSERT OR UPDATE OF latest_revision, desired_revision
    ON execution_triggers FOR EACH ROW EXECUTE FUNCTION execution_guard_atom();

CREATE TABLE execution_atom_events (
    tenant TEXT NOT NULL,
    event_id UUID NOT NULL,
    PRIMARY KEY (tenant, event_id)
);

-- Retain a compact command tombstone beyond execution receipt cleanup.
CREATE TABLE execution_atom_commands (
    tenant TEXT NOT NULL,
    binding TEXT NOT NULL,
    request_id TEXT NOT NULL,
    record_id UUID NOT NULL,
    PRIMARY KEY (tenant, binding, request_id),
    UNIQUE (tenant, binding, record_id)
);

CREATE TABLE execution_atom_cursors (
    tenant TEXT NOT NULL,
    binding TEXT NOT NULL,
    last_id TEXT NOT NULL,
    PRIMARY KEY (tenant, binding)
);

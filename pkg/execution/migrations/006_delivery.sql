-- +migrate Up
-- Outlive settled run cleanup. A second ledger entry for the same logical
-- send must not become possible just because its input receipt was purged.
CREATE TABLE execution_deliveries (
    tenant TEXT NOT NULL,
    delivery_key TEXT NOT NULL,
    request_digest BYTEA NOT NULL CHECK (octet_length(request_digest) = 32),
    attempt UUID NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('unknown','confirmed','refused','not_sent')),
    receipt_digest BYTEA CHECK (octet_length(receipt_digest) = 32),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant, delivery_key),
    CHECK ((receipt_digest IS NOT NULL) = (outcome = 'confirmed'))
);

-- The object is private throughout its lifetime. Only a winner has a
-- downloadable reference. Collection and promotion compete for the same row.
CREATE TABLE execution_artifacts (
    tenant TEXT NOT NULL,
    destination TEXT NOT NULL,
    media_type TEXT NOT NULL,
    delivery_key TEXT NOT NULL,
    request_digest BYTEA NOT NULL CHECK (octet_length(request_digest) = 32),
    attempt UUID NOT NULL,
    object_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    expires_at TIMESTAMPTZ NOT NULL,
    state TEXT NOT NULL DEFAULT 'temporary' CHECK (state IN ('temporary','winner','orphan')),
    reference UUID UNIQUE,
    size_bytes BIGINT CHECK (size_bytes > 0),
    content_digest BYTEA CHECK (octet_length(content_digest) = 32),
    CHECK ((state = 'winner') = (reference IS NOT NULL)),
    CHECK ((state = 'winner') = (size_bytes IS NOT NULL AND content_digest IS NOT NULL))
);

CREATE UNIQUE INDEX execution_artifacts_winner
    ON execution_artifacts (tenant, destination, delivery_key) WHERE state = 'winner';
CREATE INDEX execution_artifacts_cleanup
    ON execution_artifacts (tenant, destination, expires_at) WHERE state <> 'winner';

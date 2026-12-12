-- +goose Up
CREATE SCHEMA audit;
REVOKE ALL ON SCHEMA audit FROM PUBLIC;
GRANT USAGE ON SCHEMA audit TO paycore_app, paycore_readonly;

CREATE TABLE audit.audit_logs (
    id                     UUID PRIMARY KEY,
    seq                    BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    actor_id               UUID,
    actor_type             TEXT NOT NULL CHECK (actor_type IN ('USER', 'STAFF', 'SYSTEM', 'API_KEY')),
    action                 TEXT NOT NULL,
    resource_type          TEXT NOT NULL,
    resource_id            UUID NOT NULL,
    before_state           JSONB,
    after_state            JSONB,
    ip                     INET,
    request_id             TEXT,
    status_idempotency_key TEXT,
    prev_hash              BYTEA,
    hash                   BYTEA,
    occurred_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT ck_audit_account_status_key CHECK (
        status_idempotency_key IS NULL OR
        (actor_id IS NOT NULL AND actor_type = 'STAFF' AND resource_type = 'ACCOUNT'
         AND action IN ('ACCOUNT_BLOCKED', 'ACCOUNT_UNBLOCKED', 'ACCOUNT_CLOSED')
         AND status_idempotency_key ~ '^[ -~]{1,255}$')
    )
);

CREATE UNIQUE INDEX uq_audit_account_status_key
    ON audit.audit_logs (actor_id, action, status_idempotency_key)
    WHERE status_idempotency_key IS NOT NULL;

CREATE INDEX ix_audit_logs_resource_time
    ON audit.audit_logs (resource_type, resource_id, occurred_at DESC);
CREATE INDEX ix_audit_logs_actor_time
    ON audit.audit_logs (actor_id, occurred_at DESC);
CREATE INDEX ix_audit_logs_time
    ON audit.audit_logs USING BRIN (occurred_at);

-- +goose StatementBegin
CREATE FUNCTION audit.forbid_log_mutation() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, audit, pg_temp
AS $$
BEGIN
    RAISE EXCEPTION 'audit.audit_logs is append-only: % is forbidden', TG_OP
        USING ERRCODE = 'P0001';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_audit_logs_immutable
    BEFORE UPDATE OR DELETE ON audit.audit_logs
    FOR EACH ROW EXECUTE FUNCTION audit.forbid_log_mutation();
CREATE TRIGGER trg_audit_logs_no_truncate
    BEFORE TRUNCATE ON audit.audit_logs
    FOR EACH STATEMENT EXECUTE FUNCTION audit.forbid_log_mutation();

REVOKE ALL ON FUNCTION audit.forbid_log_mutation() FROM PUBLIC;
REVOKE ALL ON TABLE audit.audit_logs FROM PUBLIC;
GRANT SELECT, INSERT ON TABLE audit.audit_logs TO paycore_app;
GRANT SELECT ON TABLE audit.audit_logs TO paycore_readonly;

-- +goose Down
-- Exclude concurrent writes between the data check and the schema change.
LOCK TABLE audit.audit_logs IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM audit.audit_logs) THEN
        RAISE EXCEPTION 'audit down refused: audit_logs data present'
            USING ERRCODE = 'P0001';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE audit.audit_logs;
DROP FUNCTION audit.forbid_log_mutation();
DROP SCHEMA audit;

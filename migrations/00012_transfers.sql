-- +goose Up
CREATE SCHEMA transfers;
REVOKE ALL ON SCHEMA transfers FROM PUBLIC;
GRANT USAGE ON SCHEMA transfers TO paycore_app, paycore_readonly;

CREATE TABLE transfers.transfers (
    id UUID PRIMARY KEY,
    initiated_by UUID NOT NULL REFERENCES auth.users (id),
    sender_account_id UUID NOT NULL,
    receiver_account_id UUID NOT NULL,
    amount BIGINT NOT NULL CHECK (amount BETWEEN 1 AND 100000000000000),
    currency CHAR(3) NOT NULL,
    fee_amount BIGINT NOT NULL CHECK (fee_amount >= 0),
    fee_tariff_id UUID REFERENCES commissions.commission_tariffs (id),
    status TEXT NOT NULL CHECK (status IN ('COMPLETED', 'FAILED')),
    failure_code TEXT,
    idempotency_key TEXT NOT NULL CHECK (idempotency_key ~ '^[ -~]{1,255}$'),
    description TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 255),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at TIMESTAMPTZ,
    FOREIGN KEY (sender_account_id, currency) REFERENCES accounts.accounts (id, currency),
    FOREIGN KEY (receiver_account_id, currency) REFERENCES accounts.accounts (id, currency),
    CONSTRAINT uq_transfers_initiator_key UNIQUE (initiated_by, idempotency_key),
    UNIQUE (id, status),
    CHECK (sender_account_id <> receiver_account_id),
    CHECK (fee_amount = 0 OR fee_tariff_id IS NOT NULL),
    CHECK (
        (status = 'COMPLETED' AND failure_code IS NULL AND fee_tariff_id IS NOT NULL
         AND completed_at IS NOT NULL AND completed_at >= created_at
         AND fee_amount <= 100000000000000 - amount)
        OR
        (status = 'FAILED' AND failure_code IS NOT NULL
         AND failure_code IN ('ACCOUNT_NOT_ACTIVE', 'LIMIT_EXCEEDED', 'INSUFFICIENT_FUNDS')
         AND completed_at IS NULL)
    )
);

CREATE INDEX ix_transfers_initiator_created
    ON transfers.transfers (initiated_by, created_at DESC, id DESC);
CREATE INDEX ix_transfers_sender_created
    ON transfers.transfers (sender_account_id, created_at DESC, id DESC);
CREATE INDEX ix_transfers_completed_receiver_created
    ON transfers.transfers (receiver_account_id, created_at DESC, id DESC) WHERE status = 'COMPLETED';

CREATE TABLE transfers.transfer_status_history (
    transfer_id UUID PRIMARY KEY,
    status TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (transfer_id, status) REFERENCES transfers.transfers (id, status)
);

-- +goose StatementBegin
CREATE FUNCTION transfers.forbid_history_mutation() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, transfers, pg_temp
AS $$
BEGIN
    RAISE EXCEPTION '% on %.% is forbidden', TG_OP, TG_TABLE_SCHEMA, TG_TABLE_NAME
        USING ERRCODE = 'P0001';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_transfers_immutable
    BEFORE UPDATE OR DELETE ON transfers.transfers
    FOR EACH ROW EXECUTE FUNCTION transfers.forbid_history_mutation();
CREATE TRIGGER trg_transfers_no_truncate
    BEFORE TRUNCATE ON transfers.transfers
    FOR EACH STATEMENT EXECUTE FUNCTION transfers.forbid_history_mutation();
CREATE TRIGGER trg_transfer_history_immutable
    BEFORE UPDATE OR DELETE ON transfers.transfer_status_history
    FOR EACH ROW EXECUTE FUNCTION transfers.forbid_history_mutation();
CREATE TRIGGER trg_transfer_history_no_truncate
    BEFORE TRUNCATE ON transfers.transfer_status_history
    FOR EACH STATEMENT EXECUTE FUNCTION transfers.forbid_history_mutation();

REVOKE ALL ON FUNCTION transfers.forbid_history_mutation() FROM PUBLIC;

GRANT SELECT, INSERT ON TABLE transfers.transfers, transfers.transfer_status_history TO paycore_app;
GRANT SELECT ON TABLE transfers.transfers, transfers.transfer_status_history TO paycore_readonly;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'transfer migration is forward-only' USING ERRCODE = 'P0001';
END;
$$;
-- +goose StatementEnd

-- +goose Up
CREATE SCHEMA limits;
CREATE SCHEMA simulator;
REVOKE ALL ON SCHEMA limits, simulator FROM PUBLIC;
GRANT USAGE ON SCHEMA limits, simulator TO paycore_app, paycore_readonly;

CREATE EXTENSION btree_gist WITH SCHEMA limits;

CREATE TABLE limits.limit_rules (
    id UUID PRIMARY KEY,
    limit_type TEXT NOT NULL CHECK (limit_type IN ('MAX_SINGLE_OPERATION', 'DAILY_SIM_TOPUP', 'DAILY_OUTGOING')),
    currency CHAR(3) NOT NULL REFERENCES accounts.currencies (code),
    scope TEXT NOT NULL CHECK (scope = 'GLOBAL'),
    amount BIGINT NOT NULL CHECK (amount > 0),
    valid_from TIMESTAMPTZ NOT NULL,
    valid_to TIMESTAMPTZ,
    created_by UUID REFERENCES auth.users (id),
    approved_by UUID REFERENCES auth.users (id),
    CHECK (valid_to IS NULL OR valid_from < valid_to),
    EXCLUDE USING gist (
        limit_type limits.gist_text_ops WITH =,
        currency limits.gist_bpchar_ops WITH =,
        scope limits.gist_text_ops WITH =,
        tstzrange(valid_from, valid_to, '[)') WITH &&
    )
);

INSERT INTO limits.limit_rules (id, limit_type, currency, scope, amount, valid_from)
VALUES ('019b0000-0000-7000-8000-000000000001', 'MAX_SINGLE_OPERATION', 'RUB', 'GLOBAL', 5000000, now()),
       ('019b0000-0000-7000-8000-000000000002', 'DAILY_SIM_TOPUP', 'RUB', 'GLOBAL', 10000000, now());

CREATE TABLE limits.limit_counters (
    user_id UUID NOT NULL REFERENCES auth.users (id),
    currency CHAR(3) NOT NULL REFERENCES accounts.currencies (code),
    limit_type TEXT NOT NULL CHECK (limit_type IN ('DAILY_SIM_TOPUP', 'DAILY_OUTGOING')),
    period_start DATE NOT NULL,
    used_amount BIGINT NOT NULL DEFAULT 0 CHECK (used_amount >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, currency, limit_type, period_start)
);

CREATE TABLE simulator.test_topups (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES auth.users (id),
    account_id UUID NOT NULL,
    currency CHAR(3) NOT NULL,
    amount BIGINT NOT NULL CHECK (amount BETWEEN 1 AND 100000000000000),
    status TEXT NOT NULL CHECK (status IN ('COMPLETED', 'FAILED')),
    failure_code TEXT,
    idempotency_key TEXT NOT NULL CHECK (idempotency_key ~ '^[ -~]{1,255}$'),
    initiated_by UUID NOT NULL REFERENCES auth.users (id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (account_id, currency) REFERENCES accounts.accounts (id, currency),
    CONSTRAINT uq_simulator_topup_user_key UNIQUE (user_id, idempotency_key),
    CHECK ((status = 'FAILED') = (failure_code IS NOT NULL))
);

GRANT SELECT ON TABLE limits.limit_rules TO paycore_app, paycore_readonly;
GRANT SELECT, INSERT ON TABLE limits.limit_counters, simulator.test_topups TO paycore_app;
GRANT UPDATE (used_amount, updated_at) ON TABLE limits.limit_counters TO paycore_app;
GRANT SELECT ON TABLE limits.limit_counters, simulator.test_topups TO paycore_readonly;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'simulator migration is forward-only' USING ERRCODE = 'P0001';
END;
$$;
-- +goose StatementEnd

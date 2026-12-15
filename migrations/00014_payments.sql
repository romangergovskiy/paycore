-- +goose Up
CREATE SCHEMA payments;
REVOKE ALL ON SCHEMA payments FROM PUBLIC;
GRANT USAGE ON SCHEMA payments TO paycore_app, paycore_readonly;

CREATE TABLE payments.payments (
    id UUID PRIMARY KEY,
    merchant_id UUID NOT NULL REFERENCES merchants.merchants (id),
    merchant_account_id UUID NOT NULL,
    customer_user_id UUID REFERENCES auth.users (id),
    customer_account_id UUID,
    amount BIGINT NOT NULL CHECK (amount BETWEEN 1 AND 100000000000000),
    currency CHAR(3) NOT NULL CHECK (currency = 'RUB'),
    fee_amount BIGINT NOT NULL DEFAULT 0 CHECK (fee_amount >= 0 AND fee_amount < amount),
    fee_tariff_id UUID REFERENCES commissions.commission_tariffs (id),
    captured_amount BIGINT NOT NULL DEFAULT 0 CHECK (captured_amount IN (0, amount)),
    refunded_amount BIGINT NOT NULL DEFAULT 0 CHECK (refunded_amount = 0),
    status TEXT NOT NULL CHECK (status IN ('CREATED', 'AUTHORIZED', 'CAPTURED', 'FAILED', 'CANCELLED')),
    failure_code TEXT,
    cancel_reason TEXT CHECK (cancel_reason IN ('MERCHANT_CANCELLED', 'CHECKOUT_EXPIRED', 'VOIDED', 'AUTH_EXPIRED')),
    hold_id UUID UNIQUE,
    idempotency_key TEXT NOT NULL CHECK (idempotency_key ~ '^[ -~]{1,255}$'),
    description TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 255),
    version BIGINT NOT NULL DEFAULT 0 CHECK (version >= 0),
    authorized_at TIMESTAMPTZ,
    authorized_limit_period DATE,
    captured_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (id, currency),
    CONSTRAINT uq_payments_merchant_key UNIQUE (merchant_id, idempotency_key),
    FOREIGN KEY (merchant_account_id, currency) REFERENCES accounts.accounts (id, currency),
    FOREIGN KEY (customer_account_id, currency) REFERENCES accounts.accounts (id, currency),
    CHECK (status <> 'CREATED' OR (customer_user_id IS NULL AND customer_account_id IS NULL)),
    CHECK ((status = 'FAILED') = (failure_code IS NOT NULL)),
    CHECK ((status = 'CANCELLED') = (cancel_reason IS NOT NULL)),
    CHECK ((hold_id IS NOT NULL) = (
        status IN ('AUTHORIZED', 'CAPTURED') OR coalesce(cancel_reason IN ('VOIDED', 'AUTH_EXPIRED'), false)
    )),
    CHECK (hold_id IS NULL OR (customer_user_id IS NOT NULL AND customer_account_id IS NOT NULL)),
    CHECK ((hold_id IS NOT NULL) = (authorized_at IS NOT NULL)),
    CHECK ((hold_id IS NOT NULL) = (authorized_limit_period IS NOT NULL)),
    CHECK ((status = 'CAPTURED') = (captured_at IS NOT NULL)),
    CHECK ((status = 'CAPTURED') = (captured_amount = amount)),
    CHECK ((status = 'CAPTURED') = (fee_tariff_id IS NOT NULL)),
    CHECK (status = 'CAPTURED' OR fee_amount = 0)
);

CREATE INDEX ix_payments_merchant_created ON payments.payments (merchant_id, created_at DESC, id DESC);

CREATE TABLE payments.checkout_sessions (
    id UUID PRIMARY KEY,
    payment_id UUID NOT NULL UNIQUE REFERENCES payments.payments (id),
    token_hash BYTEA NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    token_key_version INTEGER NOT NULL CHECK (token_key_version > 0),
    status TEXT NOT NULL CHECK (status IN ('ACTIVE', 'CONFIRMED', 'FAILED', 'CANCELLED', 'EXPIRED')),
    customer_user_id UUID REFERENCES auth.users (id),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    confirmed_at TIMESTAMPTZ,
    CHECK (expires_at > created_at),
    CHECK ((status = 'CONFIRMED') = (confirmed_at IS NOT NULL)),
    CHECK (status <> 'CONFIRMED' OR customer_user_id IS NOT NULL)
);
CREATE INDEX ix_checkout_active_expiry ON payments.checkout_sessions (expires_at, payment_id)
    WHERE status = 'ACTIVE';

CREATE TABLE payments.payment_attempts (
    id UUID PRIMARY KEY,
    payment_id UUID NOT NULL REFERENCES payments.payments (id),
    attempt_number INTEGER NOT NULL CHECK (attempt_number > 0),
    operation TEXT NOT NULL CHECK (operation IN ('CONFIRM', 'CAPTURE', 'VOID')),
    status TEXT NOT NULL CHECK (status IN ('SUCCEEDED', 'FAILED')),
    error_code TEXT,
    actor_id UUID,
    started_at TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ NOT NULL,
    UNIQUE (payment_id, attempt_number),
    CHECK ((status = 'FAILED') = (error_code IS NOT NULL)),
    CHECK (finished_at >= started_at)
);

CREATE TABLE payments.payment_status_history (
    id UUID PRIMARY KEY,
    payment_id UUID NOT NULL REFERENCES payments.payments (id),
    from_status TEXT CHECK (from_status IN ('CREATED', 'AUTHORIZED')),
    to_status TEXT NOT NULL CHECK (to_status IN ('CREATED', 'AUTHORIZED', 'CAPTURED', 'FAILED', 'CANCELLED')),
    reason TEXT,
    changed_by UUID,
    changed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (
        (from_status IS NULL AND to_status = 'CREATED')
        OR (from_status IS NOT NULL AND (
            (from_status = 'CREATED' AND to_status IN ('AUTHORIZED', 'FAILED', 'CANCELLED'))
            OR (from_status = 'AUTHORIZED' AND to_status IN ('CAPTURED', 'CANCELLED'))
        ))
    )
);
CREATE INDEX ix_payment_history_payment ON payments.payment_status_history (payment_id, changed_at, id);

-- +goose StatementBegin
CREATE FUNCTION payments.forbid_history_mutation() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, payments, pg_temp
AS $$
BEGIN
    RAISE EXCEPTION 'payment status history is append-only' USING ERRCODE = 'P0001';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_payment_history_immutable
    BEFORE UPDATE OR DELETE ON payments.payment_status_history
    FOR EACH ROW EXECUTE FUNCTION payments.forbid_history_mutation();
CREATE TRIGGER trg_payment_history_no_truncate
    BEFORE TRUNCATE ON payments.payment_status_history
    FOR EACH STATEMENT EXECUTE FUNCTION payments.forbid_history_mutation();
REVOKE ALL ON FUNCTION payments.forbid_history_mutation() FROM PUBLIC;

GRANT SELECT, INSERT ON payments.payments, payments.checkout_sessions,
    payments.payment_attempts, payments.payment_status_history TO paycore_app;
GRANT SELECT ON payments.payments, payments.checkout_sessions,
    payments.payment_attempts, payments.payment_status_history TO paycore_readonly;
GRANT UPDATE (customer_user_id, customer_account_id, fee_amount, fee_tariff_id,
    captured_amount, status, failure_code, cancel_reason, hold_id, version,
    authorized_at, authorized_limit_period, captured_at, updated_at) ON payments.payments TO paycore_app;
GRANT UPDATE (status, customer_user_id, confirmed_at) ON payments.checkout_sessions TO paycore_app;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'payment migration is forward-only' USING ERRCODE = 'P0001';
END;
$$;
-- +goose StatementEnd

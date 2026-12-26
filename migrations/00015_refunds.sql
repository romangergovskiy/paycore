-- +goose Up
ALTER TABLE payments.payments
 DROP CONSTRAINT payments_status_check,
 DROP CONSTRAINT payments_refunded_amount_check,
 DROP CONSTRAINT payments_check5,
 DROP CONSTRAINT payments_check9,
 DROP CONSTRAINT payments_check10,
 DROP CONSTRAINT payments_check11,
 DROP CONSTRAINT payments_check12;

ALTER TABLE payments.payments
 ADD CHECK (status IN (
     'CREATED', 'AUTHORIZED', 'CAPTURED', 'PARTIALLY_REFUNDED', 'REFUNDED', 'FAILED', 'CANCELLED'
 )),
 ADD CHECK (
     (hold_id IS NOT NULL) = (
         status IN ('AUTHORIZED', 'CAPTURED', 'PARTIALLY_REFUNDED', 'REFUNDED')
         OR coalesce(cancel_reason IN ('VOIDED', 'AUTH_EXPIRED'), false)
     )
 ),
 ADD CHECK (
     (status IN ('CAPTURED', 'PARTIALLY_REFUNDED', 'REFUNDED')) = (captured_at IS NOT NULL)
 ),
 ADD CHECK (
     (status IN ('CAPTURED', 'PARTIALLY_REFUNDED', 'REFUNDED')) = (captured_amount = amount)
 ),
 ADD CHECK (
     (status IN ('CAPTURED', 'PARTIALLY_REFUNDED', 'REFUNDED')) = (fee_tariff_id IS NOT NULL)
 ),
 ADD CHECK (status IN ('CAPTURED', 'PARTIALLY_REFUNDED', 'REFUNDED') OR fee_amount = 0),
 ADD CHECK (refunded_amount BETWEEN 0 AND captured_amount),
 ADD CHECK (
     (status = 'PARTIALLY_REFUNDED' AND refunded_amount > 0 AND refunded_amount < captured_amount)
     OR (status = 'REFUNDED' AND refunded_amount = captured_amount AND captured_amount > 0)
     OR (status NOT IN ('PARTIALLY_REFUNDED', 'REFUNDED') AND refunded_amount = 0)
 );

ALTER TABLE payments.payment_status_history
 DROP CONSTRAINT payment_status_history_from_status_check,
 DROP CONSTRAINT payment_status_history_to_status_check,
 DROP CONSTRAINT payment_status_history_check;

ALTER TABLE payments.payment_status_history
 ADD CHECK (from_status IN ('CREATED', 'AUTHORIZED', 'CAPTURED', 'PARTIALLY_REFUNDED')),
 ADD CHECK (to_status IN (
     'CREATED', 'AUTHORIZED', 'CAPTURED', 'FAILED', 'CANCELLED', 'PARTIALLY_REFUNDED', 'REFUNDED'
 )),
 ADD CHECK (
     (from_status IS NULL AND to_status = 'CREATED')
     OR (from_status IS NOT NULL AND (
         (from_status = 'CREATED' AND to_status IN ('AUTHORIZED', 'FAILED', 'CANCELLED'))
         OR (from_status = 'AUTHORIZED' AND to_status IN ('CAPTURED', 'CANCELLED'))
         OR (from_status IN ('CAPTURED', 'PARTIALLY_REFUNDED') AND to_status IN ('PARTIALLY_REFUNDED', 'REFUNDED'))
     ))
 );
CREATE TABLE payments.refunds (
 id UUID PRIMARY KEY,
 payment_id UUID NOT NULL,
 amount BIGINT NOT NULL CHECK (amount BETWEEN 1 AND 100000000000000),
 currency CHAR(3) NOT NULL CHECK (currency = 'RUB'),
 status TEXT NOT NULL CHECK (status IN ('SUCCEEDED','FAILED')),
 failure_code TEXT CHECK (failure_code IN ('REFUND_EXCEEDS_CAPTURED','MERCHANT_INSUFFICIENT_FUNDS','INVALID_STATE','ACCOUNT_NOT_ACTIVE')),
 reason TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 255),
 idempotency_key TEXT NOT NULL CHECK (idempotency_key ~ '^[ -~]{1,255}$'),
 initiated_by UUID NOT NULL REFERENCES merchants.merchants(id),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 FOREIGN KEY (payment_id,currency) REFERENCES payments.payments(id,currency),
 UNIQUE (payment_id,idempotency_key),
 CHECK ((status = 'FAILED') = (failure_code IS NOT NULL))
);
GRANT SELECT, INSERT ON payments.refunds TO paycore_app;
GRANT SELECT ON payments.refunds TO paycore_readonly;
GRANT UPDATE (refunded_amount) ON payments.payments TO paycore_app;
ALTER TABLE merchants.api_keys DROP CONSTRAINT ck_api_keys_scopes_nonempty,
 DROP CONSTRAINT ck_api_keys_scopes_allowed;
ALTER TABLE merchants.api_keys ADD CONSTRAINT ck_api_keys_scopes_nonempty CHECK (cardinality(scopes) BETWEEN 1 AND 5),
 ADD CONSTRAINT ck_api_keys_scopes_allowed CHECK (scopes <@ ARRAY['payments:create','payments:read','payments:capture','payments:cancel','payments:refund']::text[]);
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'refund migration is forward-only'; END; $$;
-- +goose StatementEnd

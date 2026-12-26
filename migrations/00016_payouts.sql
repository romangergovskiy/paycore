-- +goose Up
CREATE TABLE merchants.payouts (
 id UUID PRIMARY KEY,
 merchant_id UUID NOT NULL REFERENCES merchants.merchants(id),
 account_id UUID NOT NULL,
 amount BIGINT NOT NULL CHECK (amount BETWEEN 1 AND 100000000000000),
 currency CHAR(3) NOT NULL CHECK (currency = 'RUB'),
 status TEXT NOT NULL CHECK (status IN ('COMPLETED','FAILED')),
 failure_code TEXT CHECK (failure_code IN ('INSUFFICIENT_FUNDS','ACCOUNT_NOT_ACTIVE','PAYOUT_SOURCE_INSUFFICIENT')),
 idempotency_key TEXT NOT NULL CHECK (idempotency_key ~ '^[ -~]{1,255}$'),
 requested_by UUID NOT NULL REFERENCES auth.users(id),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 FOREIGN KEY (account_id,currency) REFERENCES accounts.accounts(id,currency),
 UNIQUE (merchant_id,idempotency_key),
 CHECK ((status = 'FAILED') = (failure_code IS NOT NULL))
);
GRANT SELECT, INSERT ON merchants.payouts TO paycore_app;
GRANT SELECT ON merchants.payouts TO paycore_readonly;
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'payout migration is forward-only'; END; $$;
-- +goose StatementEnd

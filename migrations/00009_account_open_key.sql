-- +goose Up
ALTER TABLE accounts.accounts
    ADD COLUMN open_idempotency_key TEXT,
    ADD CONSTRAINT ck_accounts_open_idempotency_key CHECK (
        open_idempotency_key IS NULL OR
        (user_id IS NOT NULL AND open_idempotency_key ~ '^[ -~]{1,255}$')
    );

CREATE UNIQUE INDEX uq_accounts_user_open_key
    ON accounts.accounts (user_id, open_idempotency_key)
    WHERE open_idempotency_key IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION accounts.forbid_open_key_mutation() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, accounts, pg_temp
AS $$
BEGIN
    IF NEW.open_idempotency_key IS DISTINCT FROM OLD.open_idempotency_key
        OR (OLD.open_idempotency_key IS NOT NULL AND NEW.user_id IS DISTINCT FROM OLD.user_id)
    THEN
        RAISE EXCEPTION 'accounts open idempotency key is immutable'
            USING ERRCODE = 'P0001';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_accounts_open_key_immutable
    BEFORE UPDATE OF open_idempotency_key, user_id ON accounts.accounts
    FOR EACH ROW EXECUTE FUNCTION accounts.forbid_open_key_mutation();

REVOKE ALL ON FUNCTION accounts.forbid_open_key_mutation() FROM PUBLIC;

-- +goose Down
-- Exclude concurrent writes between the data check and the schema change.
LOCK TABLE accounts.accounts IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM accounts.accounts WHERE open_idempotency_key IS NOT NULL) THEN
        RAISE EXCEPTION 'account open key down refused: durable keys present'
            USING ERRCODE = 'P0001';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER trg_accounts_open_key_immutable ON accounts.accounts;
DROP FUNCTION accounts.forbid_open_key_mutation();
DROP INDEX accounts.uq_accounts_user_open_key;
ALTER TABLE accounts.accounts DROP COLUMN open_idempotency_key;

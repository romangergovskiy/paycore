-- +goose Up

ALTER TABLE merchants.merchants
    ADD COLUMN legal_name TEXT,
    ADD COLUMN display_name TEXT,
    ADD COLUMN created_by UUID REFERENCES auth.users (id) ON DELETE RESTRICT,
    ADD COLUMN onboarding_key TEXT,
    ADD COLUMN status TEXT NOT NULL DEFAULT 'ACTIVE',
    ADD COLUMN created_at TIMESTAMPTZ NOT NULL DEFAULT now();

UPDATE merchants.merchants
   SET legal_name = 'Existing merchant ' || id::text,
       display_name = 'Existing merchant ' || id::text
 WHERE legal_name IS NULL OR display_name IS NULL;

ALTER TABLE merchants.merchants
    ALTER COLUMN legal_name SET NOT NULL,
    ALTER COLUMN display_name SET NOT NULL,
    ADD CONSTRAINT ck_merchants_legal_name CHECK (char_length(btrim(legal_name)) BETWEEN 1 AND 200),
    ADD CONSTRAINT ck_merchants_display_name CHECK (char_length(btrim(display_name)) BETWEEN 1 AND 100),
    ADD CONSTRAINT ck_merchants_status CHECK (status IN ('ACTIVE', 'SUSPENDED')),
    ADD CONSTRAINT ck_merchants_onboarding_key CHECK (onboarding_key IS NULL OR char_length(onboarding_key) BETWEEN 1 AND 255),
    ADD CONSTRAINT ck_merchants_onboarding_pair CHECK ((created_by IS NULL) = (onboarding_key IS NULL));

CREATE UNIQUE INDEX uq_merchants_onboarding_key
    ON merchants.merchants (created_by, onboarding_key)
    WHERE created_by IS NOT NULL AND onboarding_key IS NOT NULL;

-- Historical stub rows are backfilled with NULL creator/key. Prevent new
-- rows from the application role from bypassing the atomic onboarding path.
-- +goose StatementBegin
CREATE FUNCTION merchants.require_onboarding_for_app_insert()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF session_user = 'paycore_app'
       AND (NEW.created_by IS NULL OR NEW.onboarding_key IS NULL) THEN
        RAISE EXCEPTION 'MERCHANT_ONBOARDING_REQUIRED: use merchant onboarding'
            USING ERRCODE = '23514', CONSTRAINT = 'ck_merchants_onboarding_required';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_merchants_require_onboarding
    BEFORE INSERT ON merchants.merchants
    FOR EACH ROW EXECUTE FUNCTION merchants.require_onboarding_for_app_insert();

CREATE TABLE merchants.merchant_members (
    merchant_id UUID NOT NULL REFERENCES merchants.merchants (id) ON DELETE RESTRICT,
    user_id UUID NOT NULL REFERENCES auth.users (id) ON DELETE RESTRICT,
    member_role TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pk_merchant_members PRIMARY KEY (merchant_id, user_id),
    CONSTRAINT ck_merchant_members_role CHECK (member_role IN ('OWNER', 'DEVELOPER', 'VIEWER'))
);

CREATE INDEX ix_merchant_members_user_id ON merchants.merchant_members (user_id, merchant_id);
CREATE UNIQUE INDEX uq_merchant_members_one_owner
    ON merchants.merchant_members (merchant_id)
    WHERE member_role = 'OWNER';

CREATE TABLE merchants.api_keys (
    id UUID PRIMARY KEY,
    merchant_id UUID NOT NULL REFERENCES merchants.merchants (id) ON DELETE RESTRICT,
    key_prefix TEXT NOT NULL,
    key_hash BYTEA NOT NULL,
    mode TEXT NOT NULL DEFAULT 'TEST',
    scopes TEXT[] NOT NULL,
    created_by UUID NOT NULL REFERENCES auth.users (id) ON DELETE RESTRICT,
    issuance_key TEXT NOT NULL,
    request_hash BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    CONSTRAINT uq_api_keys_key_prefix UNIQUE (key_prefix),
    CONSTRAINT uq_api_keys_issuance_key UNIQUE (created_by, issuance_key),
    CONSTRAINT ck_api_keys_hash_length CHECK (octet_length(key_hash) = 32),
    CONSTRAINT ck_api_keys_request_hash_length CHECK (octet_length(request_hash) = 32),
    CONSTRAINT ck_api_keys_issuance_key CHECK (char_length(issuance_key) BETWEEN 1 AND 255),
    CONSTRAINT ck_api_keys_mode CHECK (mode = 'TEST'),
    CONSTRAINT ck_api_keys_prefix CHECK (key_prefix ~ '^pc_test_[A-Za-z0-9_-]{8}$'),
    CONSTRAINT ck_api_keys_expiry CHECK (expires_at IS NULL OR expires_at > created_at),
    CONSTRAINT ck_api_keys_scopes_nonempty CHECK (cardinality(scopes) BETWEEN 1 AND 4),
    CONSTRAINT ck_api_keys_scopes_allowed CHECK (
        scopes <@ ARRAY['payments:create', 'payments:read', 'payments:capture', 'payments:cancel']::TEXT[]
    )
);

CREATE INDEX ix_api_keys_merchant_created ON merchants.api_keys (merchant_id, created_at DESC, id DESC);
-- +goose StatementBegin
CREATE FUNCTION merchants.protect_api_key_hash()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.key_hash IS DISTINCT FROM OLD.key_hash
       OR NEW.key_prefix IS DISTINCT FROM OLD.key_prefix
       OR NEW.merchant_id IS DISTINCT FROM OLD.merchant_id
       OR NEW.mode IS DISTINCT FROM OLD.mode
       OR NEW.scopes IS DISTINCT FROM OLD.scopes
       OR NEW.created_by IS DISTINCT FROM OLD.created_by
       OR NEW.issuance_key IS DISTINCT FROM OLD.issuance_key
       OR NEW.request_hash IS DISTINCT FROM OLD.request_hash
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'API_KEY_IMMUTABLE: key material and scope are immutable'
            USING ERRCODE = '23514', CONSTRAINT = 'ck_api_keys_immutable';
    END IF;
    IF OLD.revoked_at IS NOT NULL AND NEW.revoked_at IS DISTINCT FROM OLD.revoked_at THEN
        RAISE EXCEPTION 'API_KEY_REVOKED: revocation is terminal'
            USING ERRCODE = '23514', CONSTRAINT = 'ck_api_keys_revoked_terminal';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_api_keys_immutable
    BEFORE UPDATE ON merchants.api_keys
    FOR EACH ROW EXECUTE FUNCTION merchants.protect_api_key_hash();

REVOKE ALL ON TABLE merchants.merchants, merchants.merchant_members, merchants.api_keys FROM PUBLIC;
GRANT USAGE ON SCHEMA merchants TO paycore_app, paycore_readonly;
GRANT SELECT, INSERT ON TABLE merchants.merchants TO paycore_app;
GRANT SELECT, INSERT ON TABLE merchants.merchant_members TO paycore_app;
GRANT SELECT, INSERT ON TABLE merchants.api_keys TO paycore_app;
GRANT UPDATE (revoked_at) ON TABLE merchants.api_keys TO paycore_app;
GRANT SELECT ON TABLE merchants.merchants, merchants.merchant_members, merchants.api_keys TO paycore_readonly;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM merchants.merchant_members)
       OR EXISTS (SELECT 1 FROM merchants.api_keys)
       OR EXISTS (SELECT 1 FROM accounts.accounts WHERE merchant_id IS NOT NULL) THEN
        RAISE EXCEPTION 'stage F data exists; refusing destructive downgrade';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS trg_api_keys_immutable ON merchants.api_keys;
DROP FUNCTION IF EXISTS merchants.protect_api_key_hash();
DROP TABLE IF EXISTS merchants.api_keys;
DROP TRIGGER IF EXISTS trg_merchants_require_onboarding ON merchants.merchants;
DROP FUNCTION IF EXISTS merchants.require_onboarding_for_app_insert();
DROP INDEX IF EXISTS merchants.uq_merchant_members_one_owner;
DROP INDEX IF EXISTS merchants.ix_merchant_members_user_id;
DROP TABLE IF EXISTS merchants.merchant_members;
DROP INDEX IF EXISTS merchants.uq_merchants_onboarding_key;
ALTER TABLE merchants.merchants
    DROP CONSTRAINT IF EXISTS ck_merchants_legal_name,
    DROP CONSTRAINT IF EXISTS ck_merchants_display_name,
    DROP CONSTRAINT IF EXISTS ck_merchants_status,
    DROP CONSTRAINT IF EXISTS ck_merchants_onboarding_key,
    DROP CONSTRAINT IF EXISTS ck_merchants_onboarding_pair,
    DROP COLUMN IF EXISTS onboarding_key,
    DROP COLUMN IF EXISTS created_by,
    DROP COLUMN IF EXISTS legal_name,
    DROP COLUMN IF EXISTS display_name,
    DROP COLUMN IF EXISTS status,
    DROP COLUMN IF EXISTS created_at;
REVOKE USAGE ON SCHEMA merchants FROM paycore_app, paycore_readonly;

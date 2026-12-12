-- +goose Up
CREATE SCHEMA commissions;
REVOKE ALL ON SCHEMA commissions FROM PUBLIC;
GRANT USAGE ON SCHEMA commissions TO paycore_app, paycore_readonly;

CREATE TABLE commissions.commission_tariffs (
    id UUID PRIMARY KEY,
    tariff_code TEXT NOT NULL CHECK (tariff_code <> ''),
    version INTEGER NOT NULL CHECK (version > 0),
    operation_type TEXT NOT NULL CHECK (operation_type IN ('TRANSFER_P2P', 'TRANSFER_OWN', 'PAYMENT')),
    merchant_id UUID REFERENCES merchants.merchants (id),
    currency CHAR(3) NOT NULL REFERENCES accounts.currencies (code),
    rate_bp SMALLINT NOT NULL CHECK (rate_bp BETWEEN 0 AND 10000),
    fixed_amount BIGINT NOT NULL CHECK (fixed_amount >= 0),
    min_amount BIGINT NOT NULL CHECK (min_amount >= 0),
    max_amount BIGINT NOT NULL CHECK (max_amount >= min_amount),
    rounding_mode TEXT NOT NULL CHECK (rounding_mode = 'HALF_UP'),
    valid_from TIMESTAMPTZ NOT NULL,
    valid_to TIMESTAMPTZ,
    created_by UUID REFERENCES auth.users (id),
    approved_by UUID REFERENCES auth.users (id),
    UNIQUE (tariff_code, version),
    CHECK (valid_to IS NULL OR valid_from < valid_to),
    CHECK (merchant_id IS NULL OR (
        operation_type = 'PAYMENT' AND merchant_id <> '00000000-0000-0000-0000-000000000000'
    )),
    CHECK (operation_type <> 'TRANSFER_OWN' OR (
        rate_bp = 0 AND fixed_amount = 0 AND min_amount = 0 AND max_amount = 0
    )),
    EXCLUDE USING gist (
        operation_type limits.gist_text_ops WITH =,
        currency limits.gist_bpchar_ops WITH =,
        (coalesce(merchant_id, '00000000-0000-0000-0000-000000000000')) limits.gist_uuid_ops WITH =,
        tstzrange(valid_from, valid_to, '[)') WITH &&
    )
);

-- +goose StatementBegin
CREATE FUNCTION commissions.guard_tariff_history() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, commissions, pg_temp
AS $$
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        RAISE EXCEPTION 'tariff history cannot be truncated' USING ERRCODE = 'P0001';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.valid_from >= statement_timestamp() THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'a new tariff cannot be backdated' USING ERRCODE = 'P0001';
    END IF;

    IF OLD.valid_from > statement_timestamp() THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        IF NEW.valid_from > statement_timestamp() THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'a scheduled tariff cannot be backdated' USING ERRCODE = 'P0001';
    END IF;

    IF TG_OP = 'UPDATE' THEN
        IF (to_jsonb(NEW) - 'valid_to') = (to_jsonb(OLD) - 'valid_to')
           AND NEW.valid_to >= statement_timestamp()
           AND (OLD.valid_to IS NULL OR NEW.valid_to <= OLD.valid_to) THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE EXCEPTION 'effective tariff history is immutable' USING ERRCODE = 'P0001';
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION commissions.guard_tariff_history() FROM PUBLIC;

INSERT INTO commissions.commission_tariffs
    (id, tariff_code, version, operation_type, currency, rate_bp, fixed_amount, min_amount, max_amount, rounding_mode, valid_from)
VALUES ('019b0000-0000-7000-8000-000000000011', 'RUB_P2P', 1, 'TRANSFER_P2P', 'RUB', 50, 0, 1000, 50000, 'HALF_UP', now()),
       ('019b0000-0000-7000-8000-000000000012', 'RUB_OWN', 1, 'TRANSFER_OWN', 'RUB', 0, 0, 0, 0, 'HALF_UP', now()),
       ('019b0000-0000-7000-8000-000000000013', 'RUB_PAYMENT', 1, 'PAYMENT', 'RUB', 150, 0, 1000, 50000, 'HALF_UP', now());

CREATE TRIGGER trg_commission_tariff_history
    BEFORE INSERT OR UPDATE OR DELETE ON commissions.commission_tariffs
    FOR EACH ROW EXECUTE FUNCTION commissions.guard_tariff_history();

CREATE TRIGGER trg_commission_tariff_no_truncate
    BEFORE TRUNCATE ON commissions.commission_tariffs
    FOR EACH STATEMENT EXECUTE FUNCTION commissions.guard_tariff_history();

INSERT INTO limits.limit_rules (id, limit_type, currency, scope, amount, valid_from)
VALUES ('019b0000-0000-7000-8000-000000000003', 'DAILY_OUTGOING', 'RUB', 'GLOBAL', 10000000, now());

GRANT SELECT ON TABLE commissions.commission_tariffs TO paycore_app, paycore_readonly;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'tariff and outgoing limit migration is forward-only' USING ERRCODE = 'P0001';
END;
$$;
-- +goose StatementEnd

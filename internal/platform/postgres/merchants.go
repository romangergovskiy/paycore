package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	accountsapp "github.com/romangergovskiy/paycore/internal/accounts/application"
	accountdomain "github.com/romangergovskiy/paycore/internal/accounts/domain"
	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
	"github.com/romangergovskiy/paycore/pkg/money"
)

// NewMerchantWriter creates the merchant, OWNER membership, MERCHANT role,
// settlement account, ledger accounts, durable idempotency response, and
// outbox event in one transaction.
func NewMerchantWriter(db beginner) merchants.Create {
	return func(ctx context.Context, cmd merchants.CreateCommand, req idempotency.Request) (idempotency.Result, error) {
		if err := cmd.Validate(); err != nil {
			return idempotency.Result{}, err
		}
		if req.Scope != idempotency.UserScope(cmd.UserID) || req.Endpoint != merchants.CreateEndpoint {
			return idempotency.Result{}, idempotency.ErrKeyInvalid
		}
		var result idempotency.Result
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			result, err = ExecuteIdempotent(ctx, tx, req, func(ctx context.Context) (idempotency.Response, error) {
				return createMerchant(ctx, tx, cmd, req.Key)
			})
			return err
		})
		if uniqueConstraint(err, "uq_merchants_onboarding_key") {
			return idempotency.Result{}, idempotency.ErrKeyReused
		}
		return result, err
	}
}

func createMerchant(ctx context.Context, tx pgx.Tx, cmd merchants.CreateCommand, key string) (idempotency.Response, error) {
	merchantID, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO merchants.merchants (id, legal_name, display_name, created_by, onboarding_key, status)
		VALUES ($1, $2, $3, $4, $5, 'ACTIVE')`, merchantID, cmd.LegalName, cmd.DisplayName, cmd.UserID, key); err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO merchants.merchant_members (merchant_id, user_id, member_role)
		VALUES ($1, $2, 'OWNER')`, merchantID, cmd.UserID); err != nil {
		return idempotency.Response{}, err
	}
	// MERCHANT is issued only alongside a persisted OWNER membership. Resource
	// authorization still checks membership in the merchant module.
	if _, err := tx.Exec(ctx, `
		INSERT INTO auth.user_roles (user_id, role_code, granted_by)
		VALUES ($1, 'MERCHANT', $1) ON CONFLICT (user_id, role_code) DO NOTHING`, cmd.UserID); err != nil {
		return idempotency.Response{}, err
	}
	accountNumber, err := accountsapp.NewAccountNumber()
	if err != nil {
		return idempotency.Response{}, err
	}
	opened, err := (accountsapp.Service{
		Store:  NewAccounts(tx),
		Opener: NewLedger(tx),
	}).Open(ctx, accountdomain.OpenCommand{
		AccountNumber: accountNumber,
		MerchantID:    &merchantID,
		Purpose:       accountdomain.PurposeMerchantSettlement,
		Currency:      money.RUB,
		Name:          "PayCore settlement",
		Reason:        "MERCHANT_ONBOARDING",
		ChangedBy:     cmd.UserID,
	})
	if err != nil {
		return idempotency.Response{}, err
	}
	merchant := merchants.Merchant{
		ID:                  merchantID,
		LegalName:           cmd.LegalName,
		DisplayName:         cmd.DisplayName,
		Status:              "ACTIVE",
		MemberRole:          "OWNER",
		SettlementAccountID: opened.Account.ID,
		Currency:            string(money.RUB),
	}
	payload, err := json.Marshal(struct {
		MerchantID uuid.UUID `json:"merchant_id"`
		AccountID  uuid.UUID `json:"settlement_account_id"`
	}{merchantID, opened.Account.ID})
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType: "merchant", AggregateID: merchantID, Type: "merchant.created", Payload: payload,
	}); err != nil {
		return idempotency.Response{}, err
	}
	accountPayload, err := json.Marshal(struct {
		AccountID uuid.UUID `json:"account_id"`
	}{opened.Account.ID})
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType: "account", AggregateID: opened.Account.ID, Type: "account.opened", Payload: accountPayload,
	}); err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(merchant)
	return idempotency.Response{Status: http.StatusCreated, Body: body, ResourceType: "merchant", ResourceID: &merchantID}, err
}

func NewMerchantReader(db execQueryer) merchants.Reader { return merchantReader{q: db} }

type merchantReader struct{ q execQueryer }

func (r merchantReader) ListForUser(ctx context.Context, userID uuid.UUID) ([]merchants.Merchant, error) {
	if userID == uuid.Nil {
		return nil, merchants.ErrInvalidCommand
	}
	rows, err := r.q.Query(ctx, `
		SELECT m.id, m.legal_name, m.display_name, m.status, mm.member_role,
		       a.id, rtrim(a.currency::text)
		  FROM merchants.merchants m
		  JOIN merchants.merchant_members mm ON mm.merchant_id = m.id
		  JOIN accounts.accounts a ON a.merchant_id = m.id AND a.account_purpose = 'MERCHANT_SETTLEMENT'
		 WHERE mm.user_id = $1
		 ORDER BY m.created_at DESC, m.id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list merchants: %w", err)
	}
	defer rows.Close()
	result := make([]merchants.Merchant, 0)
	for rows.Next() {
		var m merchants.Merchant
		if err := rows.Scan(&m.ID, &m.LegalName, &m.DisplayName, &m.Status, &m.MemberRole, &m.SettlementAccountID, &m.Currency); err != nil {
			return nil, fmt.Errorf("scan merchant: %w", err)
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

func NewMerchantKeyIssuer(db beginner) merchants.IssueKey {
	return func(ctx context.Context, cmd merchants.IssueKeyCommand) (merchants.APIKey, error) {
		if err := cmd.Validate(); err != nil {
			return merchants.APIKey{}, err
		}
		var result merchants.APIKey
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var role string
			err := tx.QueryRow(ctx, `
				SELECT mm.member_role
				  FROM merchants.merchant_members mm
				  JOIN merchants.merchants m ON m.id = mm.merchant_id
			 WHERE mm.user_id = $1 AND mm.merchant_id = $2 AND m.status = 'ACTIVE'`, cmd.UserID, cmd.MerchantID).Scan(&role)
			if errors.Is(err, pgx.ErrNoRows) {
				return merchants.ErrNotFound
			}
			if err != nil {
				return err
			}
			if role != "OWNER" && role != "DEVELOPER" {
				return merchants.ErrForbidden
			}
			id, err := uuid.NewV7()
			if err != nil {
				return err
			}
			ref := make([]byte, 6)
			secretBytes := make([]byte, 32)
			if _, err := rand.Read(ref); err != nil {
				return err
			}
			if _, err := rand.Read(secretBytes); err != nil {
				return err
			}
			prefix := merchants.KeyPrefix + base64.RawURLEncoding.EncodeToString(ref)
			secret := prefix + "_" + base64.RawURLEncoding.EncodeToString(secretBytes)
			digest := sha256.Sum256([]byte(secret))
			scopes := append([]string(nil), cmd.Scopes...)
			if _, err := tx.Exec(ctx, `
				INSERT INTO merchants.api_keys (id, merchant_id, key_prefix, key_hash, mode, scopes, created_by, issuance_key, request_hash)
				VALUES ($1, $2, $3, $4, 'TEST', $5, $6, $7, $8)`, id, cmd.MerchantID, prefix, digest[:], scopes, cmd.UserID, cmd.RequestKey, cmd.RequestHash); err != nil {
				return err
			}
			result = merchants.APIKey{ID: id, MerchantID: cmd.MerchantID, Prefix: prefix, Secret: secret, Mode: "TEST", Scopes: scopes}
			return nil
		})
		if uniqueConstraint(err, "uq_api_keys_issuance_key") {
			return merchants.APIKey{}, idempotency.ErrKeyReused
		}
		return result, err
	}
}

func NewMerchantKeyRevoker(db beginner) merchants.RevokeKey {
	return func(ctx context.Context, userID, merchantID, keyID uuid.UUID) error {
		if userID == uuid.Nil || merchantID == uuid.Nil || keyID == uuid.Nil {
			return merchants.ErrInvalidCommand
		}
		return RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var role string
			err := tx.QueryRow(ctx, `
				SELECT member_role FROM merchants.merchant_members
			 WHERE merchant_id = $1 AND user_id = $2`, merchantID, userID).Scan(&role)
			if errors.Is(err, pgx.ErrNoRows) {
				return merchants.ErrNotFound
			}
			if err != nil {
				return err
			}
			if role != "OWNER" && role != "DEVELOPER" {
				return merchants.ErrForbidden
			}
			tag, err := tx.Exec(ctx, `
				UPDATE merchants.api_keys SET revoked_at = COALESCE(revoked_at, now())
				 WHERE id = $1 AND merchant_id = $2`, keyID, merchantID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return merchants.ErrNotFound
			}
			return nil
		})
	}
}

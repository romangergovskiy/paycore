package postgres

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
)

// NewPaymentKeyAuthorizer looks up the public key prefix and validates the
// secret digest, expiration, live revocation status, merchant status and exact scope.
func NewPaymentKeyAuthorizer(db execQueryer) payments.AuthorizeMerchant {
	return func(ctx context.Context, key, scope string) (uuid.UUID, error) {
		invalid := apperror.New(apperror.KindUnauthorized, "INVALID_API_KEY", "Invalid merchant API key.")
		const prefixLen = len(merchants.KeyPrefix) + 8
		if len(key) != prefixLen+1+43 || !strings.HasPrefix(key, merchants.KeyPrefix) || key[prefixLen] != '_' {
			return uuid.Nil, invalid
		}
		encoding := base64.RawURLEncoding.Strict()
		if _, err := encoding.DecodeString(key[len(merchants.KeyPrefix):prefixLen]); err != nil {
			return uuid.Nil, invalid
		}
		if _, err := encoding.DecodeString(key[prefixLen+1:]); err != nil {
			return uuid.Nil, invalid
		}
		digest := sha256.Sum256([]byte(key))
		var merchant uuid.UUID
		var stored []byte
		var scopes []string
		err := db.QueryRow(ctx, `SELECT k.merchant_id,k.key_hash,k.scopes FROM merchants.api_keys k
   JOIN merchants.merchants m ON m.id=k.merchant_id
   WHERE k.key_prefix=$1 AND k.mode='TEST' AND k.revoked_at IS NULL AND m.status='ACTIVE'
   AND (k.expires_at IS NULL OR k.expires_at > statement_timestamp())`, key[:prefixLen]).
			Scan(&merchant, &stored, &scopes)
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, invalid
		}
		if err != nil {
			return uuid.Nil, err
		}
		if subtle.ConstantTimeCompare(digest[:], stored) != 1 {
			return uuid.Nil, invalid
		}
		if !slices.Contains(scopes, scope) {
			return uuid.Nil, apperror.New(apperror.KindForbidden, "FORBIDDEN", "API key is missing the required scope.")
		}
		return merchant, nil
	}
}

func NewPaymentReader(db execQueryer) payments.Get {
	return func(ctx context.Context, merchant, id uuid.UUID) (payments.Detail, error) {
		var p payments.Detail
		err := db.QueryRow(ctx, `SELECT id,amount,currency,status,description,captured_amount,refunded_amount,fee_amount,
   failure_code,cancel_reason,created_at FROM payments.payments WHERE id=$1 AND merchant_id=$2`, id, merchant).
			Scan(&p.ID, &p.Amount, &p.Currency, &p.Status, &p.Description, &p.CapturedAmount, &p.RefundedAmount, &p.FeeAmount, &p.FailureCode, &p.CancelReason, &p.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return payments.Detail{}, apperror.New(apperror.KindNotFound, "PAYMENT_NOT_FOUND", "Payment not found.")
		}
		p.CreatedAt = p.CreatedAt.UTC()
		return p, err
	}
}

func NewCheckoutReader(db execQueryer) payments.GetCheckout {
	return func(ctx context.Context, id uuid.UUID, token string) (payments.Checkout, error) {
		var p payments.Checkout
		var hash []byte
		var status string
		var due bool
		err := db.QueryRow(ctx, `SELECT p.id,m.display_name,p.amount,p.currency,p.description,
   c.expires_at,c.token_hash,c.status,c.expires_at <= clock_timestamp()
   FROM payments.checkout_sessions c JOIN payments.payments p ON p.id=c.payment_id
   JOIN merchants.merchants m ON m.id=p.merchant_id WHERE p.id=$1`, id).
			Scan(&p.ID, &p.Merchant, &p.Amount, &p.Currency, &p.Description, &p.ExpiresAt, &hash, &status, &due)
		if errors.Is(err, pgx.ErrNoRows) {
			return payments.Checkout{}, checkoutNotFound()
		}
		if err != nil {
			return payments.Checkout{}, err
		}
		if !payments.MatchesCheckoutToken(hash, token) {
			return payments.Checkout{}, checkoutNotFound()
		}
		if status != "ACTIVE" {
			return payments.Checkout{}, apperror.New(apperror.KindConflict, "INVALID_STATE", "Checkout is no longer active.")
		}
		if due {
			return payments.Checkout{}, apperror.New(apperror.KindConflict, "CHECKOUT_EXPIRED", "Checkout has expired.")
		}
		p.ExpiresAt = p.ExpiresAt.UTC()
		return p, nil
	}
}

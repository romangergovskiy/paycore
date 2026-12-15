package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/internal/commissions"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
	"github.com/romangergovskiy/paycore/pkg/money"
)

const PaymentCreateEndpoint = "POST /api/v1/payments"

// PaymentCreateResult keeps the checkout credential separate from the
// persistable idempotency response.
type PaymentCreateResult struct {
	Result idempotency.Result
	Token  string
}

type PaymentCreateCommand struct {
	MerchantID  uuid.UUID
	Amount      int64
	Description string
}

func NewPaymentCreator(db beginner, tokens payments.CheckoutTokens) func(context.Context, PaymentCreateCommand, idempotency.Request) (PaymentCreateResult, error) {
	return func(ctx context.Context, cmd PaymentCreateCommand, req idempotency.Request) (PaymentCreateResult, error) {
		var result PaymentCreateResult
		if cmd.MerchantID == uuid.Nil || cmd.Amount < 1 || cmd.Amount > 100000000000000 ||
			!utf8.ValidString(cmd.Description) || utf8.RuneCountInString(cmd.Description) > 255 || strings.ContainsRune(cmd.Description, 0) {
			return result, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid payment request.")
		}
		if req.Scope != idempotency.MerchantScope(cmd.MerchantID) || req.Endpoint != PaymentCreateEndpoint {
			return result, idempotency.ErrKeyInvalid
		}
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			result = PaymentCreateResult{}
			var err error
			result.Result, err = ExecuteIdempotent(ctx, tx, req, func(ctx context.Context) (idempotency.Response, error) {
				return createPayment(ctx, tx, tokens, cmd, req.Key)
			})
			if err != nil || result.Result.Response.Status != http.StatusCreated {
				return err
			}
			id := result.Result.Response.ResourceID
			if id == nil {
				return errors.New("created payment response lacks resource ID")
			}
			var version int
			var hash []byte
			if err := tx.QueryRow(ctx, `
				SELECT cs.token_key_version, cs.token_hash
				  FROM payments.checkout_sessions cs
				  JOIN payments.payments p ON p.id = cs.payment_id
				 WHERE p.id = $1 AND p.merchant_id = $2`, *id, cmd.MerchantID).Scan(&version, &hash); err != nil {
				return err
			}
			token, err := tokens.Token(version, *id)
			if err != nil {
				return err
			}
			if !payments.MatchesCheckoutToken(hash, token) {
				return errors.New("checkout token key does not match stored digest")
			}
			result.Token = token
			return nil
		})
		if uniqueConstraint(err, "uq_payments_merchant_key") {
			return PaymentCreateResult{}, idempotency.ErrKeyReused
		}
		if err != nil {
			return PaymentCreateResult{}, err
		}
		return result, nil
	}
}

func createPayment(ctx context.Context, tx pgx.Tx, tokens payments.CheckoutTokens, cmd PaymentCreateCommand, key string) (idempotency.Response, error) {
	var seen bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM payments.payments WHERE merchant_id = $1 AND idempotency_key = $2)
	`, cmd.MerchantID, key).Scan(&seen); err != nil {
		return idempotency.Response{}, err
	}
	if seen {
		return idempotency.Response{}, idempotency.ErrKeyReused
	}
	var account uuid.UUID
	var now time.Time
	err := tx.QueryRow(ctx, `
		SELECT a.id, now()
		  FROM accounts.accounts a
		  JOIN merchants.merchants m ON m.id = a.merchant_id
		 WHERE a.merchant_id = $1 AND a.currency = 'RUB' AND a.account_purpose = 'MERCHANT_SETTLEMENT'
		   AND a.status = 'ACTIVE' AND m.status = 'ACTIVE'
		 FOR SHARE OF a`, cmd.MerchantID).Scan(&account, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		return paymentCreateRejection("ACCOUNT_NOT_ACTIVE", "An active merchant settlement account is required.")
	}
	if err != nil {
		return idempotency.Response{}, err
	}
	tariff, err := FindCommissionTariff(ctx, tx, commissions.Payment, money.RUB, &cmd.MerchantID, now)
	if err != nil {
		return idempotency.Response{}, err
	}
	amount, err := money.FromMinor(cmd.Amount, money.RUB)
	if err != nil {
		return idempotency.Response{}, err
	}
	fee, err := tariff.Fee(amount)
	if err != nil {
		return idempotency.Response{}, err
	}
	if fee.Amount() >= cmd.Amount {
		return paymentCreateRejection("AMOUNT_TOO_SMALL", "The amount must exceed the commission.")
	}

	id, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	sessionID, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	historyID, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	version := tokens.ActiveVersion()
	token, err := tokens.Token(version, id)
	if err != nil {
		return idempotency.Response{}, err
	}
	digest := sha256.Sum256([]byte(token))
	expires := now.Add(30 * time.Minute)
	if _, err := tx.Exec(ctx, `
		INSERT INTO payments.payments (id, merchant_id, merchant_account_id, amount, currency, status, idempotency_key, description)
		VALUES ($1, $2, $3, $4, 'RUB', 'CREATED', $5, $6)
	`, id, cmd.MerchantID, account, cmd.Amount, key, cmd.Description); err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payments.checkout_sessions (id, payment_id, token_hash, token_key_version, status, expires_at)
		VALUES ($1, $2, $3, $4, 'ACTIVE', $5)
	`, sessionID, id, digest[:], version, expires); err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payments.payment_status_history (id, payment_id, to_status) VALUES ($1, $2, 'CREATED')
	`, historyID, id); err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(struct {
		ID        uuid.UUID `json:"id"`
		Status    string    `json:"status"`
		ExpiresAt time.Time `json:"expires_at"`
	}{id, "CREATED", expires.UTC()})
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType: "payment", AggregateID: id, Type: "payment.created", Payload: body,
	}); err != nil {
		return idempotency.Response{}, err
	}
	return idempotency.Response{Status: http.StatusCreated, Body: body, ResourceType: "payment", ResourceID: &id}, nil
}

func paymentCreateRejection(code, message string) (idempotency.Response, error) {
	body, err := json.Marshal(map[string]map[string]string{"error": {"code": code, "message": message}})
	return idempotency.Response{Status: http.StatusUnprocessableEntity, Body: body}, err
}

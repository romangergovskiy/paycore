package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/internal/commissions"
	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
	"github.com/romangergovskiy/paycore/pkg/money"
)

const PaymentCaptureEndpoint = payments.CaptureEndpoint

// NewPaymentCapturer expects merchantID from an authenticated key with the
// payments:capture scope. The transaction also scopes the payment to that merchant.
func NewPaymentCapturer(db beginner) func(context.Context, uuid.UUID, uuid.UUID, string) (idempotency.Result, error) {
	return func(ctx context.Context, merchantID, paymentID uuid.UUID, key string) (idempotency.Result, error) {
		if merchantID == uuid.Nil || paymentID == uuid.Nil {
			return idempotency.Result{}, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid payment request.")
		}
		req := idempotency.Request{
			Scope: idempotency.MerchantScope(merchantID), Endpoint: PaymentCaptureEndpoint, Key: key,
			Hash: idempotency.Hash(PaymentCaptureEndpoint, []string{paymentID.String()}, nil),
		}
		var result idempotency.Result
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			result, err = ExecuteIdempotent(ctx, tx, req, func(ctx context.Context) (idempotency.Response, error) {
				return capturePayment(ctx, tx, merchantID, paymentID)
			})
			return err
		})
		if err != nil {
			return idempotency.Result{}, err
		}
		return result, nil
	}
}

type authorizedPayment struct {
	id, merchant, settlement uuid.UUID
	buyer, account, hold     *uuid.UUID
	status                   string
	amount                   int64
}

func capturePayment(ctx context.Context, tx pgx.Tx, merchantID, paymentID uuid.UUID) (idempotency.Response, error) {
	p := authorizedPayment{id: paymentID, merchant: merchantID}
	err := tx.QueryRow(ctx, `
		SELECT merchant_account_id, customer_user_id, customer_account_id, hold_id, status, amount
		  FROM payments.payments WHERE id = $1 AND merchant_id = $2 FOR UPDATE`, paymentID, merchantID).
		Scan(&p.settlement, &p.buyer, &p.account, &p.hold, &p.status, &p.amount)
	if errors.Is(err, pgx.ErrNoRows) {
		return idempotency.Response{}, apperror.New(apperror.KindNotFound, "PAYMENT_NOT_FOUND", "Payment not found.")
	}
	if err != nil {
		return idempotency.Response{}, err
	}
	if p.status != "AUTHORIZED" {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "INVALID_STATE", "Payment is not authorized.")
	}
	if p.buyer == nil || p.account == nil || p.hold == nil {
		return idempotency.Response{}, errors.New("authorized payment is missing its customer or hold")
	}
	var holdStatus string
	var expires, now time.Time
	if err := tx.QueryRow(ctx, `
		SELECT status, expires_at, clock_timestamp() FROM ledger.holds
		 WHERE id = $1 AND reference_type = 'PAYMENT' AND reference_id = $2
		   AND account_id = $3 AND amount = $4 AND currency = 'RUB'`,
		*p.hold, p.id, *p.account, p.amount).Scan(&holdStatus, &expires, &now); err != nil {
		return idempotency.Response{}, err
	}
	if holdStatus != "ACTIVE" {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "INVALID_STATE", "Hold is not active.")
	}
	if !now.Before(expires) {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "AUTH_EXPIRED", "Payment authorization has expired.")
	}
	accounts, err := lockCheckoutAccounts(ctx, tx, *p.account, p.settlement)
	if err != nil {
		return idempotency.Response{}, err
	}
	buyer, shop := accounts[*p.account], accounts[p.settlement]
	if buyer.user == nil || *buyer.user != *p.buyer || shop.merchant == nil || *shop.merchant != p.merchant {
		return idempotency.Response{}, errors.New("capture account ownership mismatch")
	}
	if buyer.status != "ACTIVE" || shop.status != "ACTIVE" {
		return failCapture(ctx, tx, p.id, "ACCOUNT_NOT_ACTIVE", "Both accounts must be active.")
	}
	lg := NewLedger(tx)
	if _, err := lg.Lock(ctx, []uuid.UUID{*p.account, p.settlement}); err != nil {
		return idempotency.Response{}, err
	}
	// Waiting for an account or balance lock can consume the remaining TTL.
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return idempotency.Response{}, err
	}
	if !now.Before(expires) {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "AUTH_EXPIRED", "Payment authorization has expired.")
	}
	tariff, err := FindCommissionTariff(ctx, tx, commissions.Payment, money.RUB, &p.merchant, now)
	if err != nil {
		return idempotency.Response{}, err
	}
	amount, err := money.FromMinor(p.amount, money.RUB)
	if err != nil {
		return idempotency.Response{}, err
	}
	fee, err := tariff.Fee(amount)
	if err != nil {
		return idempotency.Response{}, err
	}
	if fee.Amount() >= p.amount {
		return failCapture(ctx, tx, p.id, "FEE_EXCEEDS_PAYMENT", "Commission must be below the payment amount.")
	}
	if err := postCapture(ctx, tx, lg, p, fee.Amount(), now.UTC()); err != nil {
		return idempotency.Response{}, err
	}
	// The journal gateway may wait on the fee bucket. Reject and roll back
	// uncommitted ledger writes if the reservation expires during that wait.
	var holdStillValid bool
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp() < $1::timestamptz`, expires).Scan(&holdStillValid); err != nil {
		return idempotency.Response{}, err
	}
	if !holdStillValid {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "AUTH_EXPIRED", "Payment authorization has expired.")
	}
	var version int64
	if err := tx.QueryRow(ctx, `
		UPDATE payments.payments SET status = 'CAPTURED', captured_amount = amount, fee_amount = $2,
		  fee_tariff_id = $3, captured_at = $4, updated_at = $4, version = version + 1
		 WHERE id = $1 AND status = 'AUTHORIZED' RETURNING version`, p.id, fee.Amount(), tariff.ID, now).Scan(&version); err != nil {
		return idempotency.Response{}, err
	}
	if err := recordCaptureAttempt(ctx, tx, p.id, "SUCCEEDED", ""); err != nil {
		return idempotency.Response{}, err
	}
	history, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payments.payment_status_history (id, payment_id, from_status, to_status)
		VALUES ($1, $2, 'AUTHORIZED', 'CAPTURED')`, history, p.id); err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(struct {
		ID             uuid.UUID `json:"id"`
		Status         string    `json:"status"`
		CapturedAmount int64     `json:"captured_amount"`
		FeeAmount      int64     `json:"fee_amount"`
	}{p.id, "CAPTURED", p.amount, fee.Amount()})
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType: "payment", AggregateID: p.id, AggregateVersion: version, Type: "payment.captured", Payload: body,
	}); err != nil {
		return idempotency.Response{}, err
	}
	return idempotency.Response{Status: http.StatusOK, Body: body, ResourceType: "payment", ResourceID: &p.id}, nil
}

func postCapture(ctx context.Context, tx pgx.Tx, lg ledger.Poster, p authorizedPayment, fee int64, date time.Time) error {
	var held, settlement uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT b.id, m.id FROM ledger.ledger_accounts b CROSS JOIN ledger.ledger_accounts m
		 WHERE b.account_id = $1 AND b.kind = 'HOLD' AND m.account_id = $2 AND m.kind = 'AVAILABLE'`, *p.account, p.settlement).
		Scan(&held, &settlement); err != nil {
		return err
	}
	entries := []ledger.Entry{
		{LedgerAccountID: held, Type: ledger.Debit, Amount: p.amount, Currency: "RUB"},
		{LedgerAccountID: settlement, Type: ledger.Credit, Amount: p.amount - fee, Currency: "RUB"},
	}
	if fee > 0 {
		var feeAccount uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT id FROM ledger.ledger_accounts
			 WHERE owner_type = 'SYSTEM' AND system_code = 'FEE_INCOME_PAYMENTS' AND currency = 'RUB'`).Scan(&feeAccount); err != nil {
			return err
		}
		entries = append(entries, ledger.Entry{LedgerAccountID: feeAccount, Type: ledger.Credit, Amount: fee, Currency: "RUB"})
	}
	journal, err := uuid.NewV7()
	if err != nil {
		return err
	}
	for i := range entries {
		entries[i].ID, err = uuid.NewV7()
		if err != nil {
			return err
		}
	}
	_, err = ledger.WithValidation(lg).Post(ctx, ledger.Command{
		JournalID: journal, Operation: ledger.OpHoldCapture, ReferenceType: "HOLD", ReferenceID: *p.hold,
		AccountingDate: date, Entries: entries,
		Hold: &ledger.HoldAction{Action: ledger.HoldCapture, HoldID: *p.hold, AccountID: *p.account, Amount: p.amount, Currency: "RUB"},
	})
	return err
}

func failCapture(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID, code, message string) (idempotency.Response, error) {
	if err := recordCaptureAttempt(ctx, tx, paymentID, "FAILED", code); err != nil {
		return idempotency.Response{}, err
	}
	return paymentCreateRejection(code, message)
}

func recordCaptureAttempt(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID, status, code string) error {
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	// The payment row lock serializes attempt numbering.
	_, err = tx.Exec(ctx, `
		INSERT INTO payments.payment_attempts
		  (id, payment_id, attempt_number, operation, status, error_code, started_at, finished_at)
		SELECT $1, $2, coalesce(max(attempt_number), 0) + 1, 'CAPTURE', $3, NULLIF($4, ''), now(), now()
		  FROM payments.payment_attempts WHERE payment_id = $2`, id, paymentID, status, code)
	return err
}

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
)

func NewPaymentRefunder(db beginner) payments.Refund {
	return func(ctx context.Context, cmd payments.RefundCommand) (idempotency.Result, error) {
		var result idempotency.Result
		if cmd.MerchantID == uuid.Nil || cmd.PaymentID == uuid.Nil || cmd.Amount < 1 || cmd.Amount > 100000000000000 ||
			!utf8.ValidString(cmd.Reason) || utf8.RuneCountInString(cmd.Reason) > 255 || strings.ContainsRune(cmd.Reason, 0) {
			return result, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid refund request.")
		}
		if cmd.Request.Scope != idempotency.MerchantScope(cmd.MerchantID) || cmd.Request.Endpoint != payments.RefundEndpoint {
			return result, idempotency.ErrKeyInvalid
		}
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			result, err = ExecuteIdempotent(ctx, tx, cmd.Request, func(ctx context.Context) (idempotency.Response, error) {
				return refundPayment(ctx, tx, cmd)
			})
			return err
		})
		if err != nil {
			return result, err
		}
		if result.Response.Status == http.StatusCreated {
			result.Response.Body, err = idempotency.CanonicalJSON(result.Response.Body)
		}
		return result, err
	}
}

func refundPayment(ctx context.Context, tx pgx.Tx, c payments.RefundCommand) (idempotency.Response, error) {
	var merchantAccount uuid.UUID
	var buyer, buyerUser *uuid.UUID
	var status string
	var captured, refunded int64
	err := tx.QueryRow(ctx, `SELECT merchant_account_id, customer_account_id, customer_user_id,status,captured_amount,refunded_amount
 FROM payments.payments WHERE id=$1 AND merchant_id=$2 FOR UPDATE`, c.PaymentID, c.MerchantID).Scan(&merchantAccount, &buyer, &buyerUser, &status, &captured, &refunded)
	if errors.Is(err, pgx.ErrNoRows) {
		return idempotency.Response{}, apperror.New(apperror.KindNotFound, "PAYMENT_NOT_FOUND", "Payment not found.")
	}
	if err != nil {
		return idempotency.Response{}, err
	}
	var exists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM payments.refunds WHERE payment_id=$1 AND idempotency_key=$2)`, c.PaymentID, c.Request.Key).Scan(&exists); err != nil {
		return idempotency.Response{}, err
	}
	if exists {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency key was already used.")
	}
	id, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	fail := func(code, message string) (idempotency.Response, error) {
		_, err := tx.Exec(ctx, `INSERT INTO payments.refunds(id,payment_id,amount,currency,status,failure_code,reason,idempotency_key,initiated_by)
 VALUES($1,$2,$3,'RUB','FAILED',$4,$5,$6,$7)`, id, c.PaymentID, c.Amount, code, c.Reason, c.Request.Key, c.MerchantID)
		if err != nil {
			return idempotency.Response{}, err
		}
		return paymentCreateRejection(code, message)
	}
	if status != "CAPTURED" && status != "PARTIALLY_REFUNDED" {
		return fail("INVALID_STATE", "Payment cannot be refunded.")
	}
	if c.Amount > captured-refunded {
		return fail("REFUND_EXCEEDS_CAPTURED", "Refund exceeds captured amount.")
	}
	if buyer == nil || buyerUser == nil {
		return idempotency.Response{}, errors.New("captured payment missing buyer")
	}
	accounts, err := lockCheckoutAccounts(ctx, tx, *buyer, merchantAccount)
	if err != nil {
		return idempotency.Response{}, err
	}
	b, shop := accounts[*buyer], accounts[merchantAccount]
	if b.user == nil || *b.user != *buyerUser || shop.merchant == nil || *shop.merchant != c.MerchantID {
		return idempotency.Response{}, errors.New("refund account ownership mismatch")
	}
	if (b.status != "ACTIVE" && b.status != "BLOCKED") || shop.status != "ACTIVE" {
		return fail("ACCOUNT_NOT_ACTIVE", "Account is not active.")
	}
	lg := NewLedger(tx)
	balances, err := lg.Lock(ctx, []uuid.UUID{*buyer, merchantAccount})
	if err != nil {
		return idempotency.Response{}, err
	}
	var available int64
	for _, b := range balances {
		if b.AccountID == merchantAccount {
			available = b.Available
		}
	}
	if available < c.Amount {
		return fail("MERCHANT_INSUFFICIENT_FUNDS", "Insufficient merchant funds.")
	}
	var debit, credit uuid.UUID
	err = tx.QueryRow(ctx, `SELECT m.id,b.id FROM ledger.ledger_accounts m CROSS JOIN ledger.ledger_accounts b
 WHERE m.account_id=$1 AND m.kind='AVAILABLE' AND b.account_id=$2 AND b.kind='AVAILABLE'`, merchantAccount, *buyer).Scan(&debit, &credit)
	if err != nil {
		return idempotency.Response{}, err
	}
	journal, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	entries := []ledger.Entry{{LedgerAccountID: debit, Type: ledger.Debit, Amount: c.Amount, Currency: "RUB"}, {LedgerAccountID: credit, Type: ledger.Credit, Amount: c.Amount, Currency: "RUB"}}
	for i := range entries {
		entries[i].ID, err = uuid.NewV7()
		if err != nil {
			return idempotency.Response{}, err
		}
	}
	var accountingDate time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&accountingDate); err != nil {
		return idempotency.Response{}, err
	}
	_, err = ledger.WithValidation(lg).Post(ctx, ledger.Command{JournalID: journal, Operation: ledger.OpRefund, ReferenceType: "REFUND", ReferenceID: id, AccountingDate: accountingDate.UTC(), Entries: entries})
	if err != nil {
		return idempotency.Response{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO payments.refunds(id,payment_id,amount,currency,status,reason,idempotency_key,initiated_by)
 VALUES($1,$2,$3,'RUB','SUCCEEDED',$4,$5,$6)`, id, c.PaymentID, c.Amount, c.Reason, c.Request.Key, c.MerchantID)
	if err != nil {
		return idempotency.Response{}, err
	}
	var version int64
	var next string
	err = tx.QueryRow(ctx, `UPDATE payments.payments SET refunded_amount=refunded_amount+$2,
 status=CASE WHEN refunded_amount+$2=captured_amount THEN 'REFUNDED' ELSE 'PARTIALLY_REFUNDED' END,
 version=version+1,updated_at=now() WHERE id=$1 RETURNING version,status`, c.PaymentID, c.Amount).Scan(&version, &next)
	if err != nil {
		return idempotency.Response{}, err
	}
	hid, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO payments.payment_status_history(id,payment_id,from_status,to_status) VALUES($1,$2,$3,$4)`, hid, c.PaymentID, status, next)
	if err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(map[string]any{"id": id, "payment_id": c.PaymentID, "amount": c.Amount, "currency": "RUB", "status": "SUCCEEDED"})
	if err != nil {
		return idempotency.Response{}, err
	}
	_, err = InsertOutboxEvent(ctx, tx, outbox.Event{AggregateType: "payment", AggregateID: c.PaymentID, AggregateVersion: version, Type: "refund.succeeded", Payload: body})
	if err != nil {
		return idempotency.Response{}, err
	}
	return idempotency.Response{Status: http.StatusCreated, Body: body, ResourceType: "refund", ResourceID: &id}, nil
}

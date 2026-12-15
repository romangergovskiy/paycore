package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
	"github.com/romangergovskiy/paycore/pkg/money"
)

const PaymentConfirmEndpoint = "POST /api/v1/checkout/{id}/confirm"

type PaymentConfirmCommand struct {
	PaymentID uuid.UUID
	UserID    uuid.UUID
	AccountID uuid.UUID
	Token     string
}

func NewPaymentConfirmer(db beginner) func(context.Context, PaymentConfirmCommand, string) (idempotency.Result, error) {
	return func(ctx context.Context, cmd PaymentConfirmCommand, key string) (idempotency.Result, error) {
		if cmd.PaymentID == uuid.Nil || cmd.UserID == uuid.Nil || cmd.AccountID == uuid.Nil || len(cmd.Token) != 43 {
			return idempotency.Result{}, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid checkout request.")
		}
		req := idempotency.Request{
			Scope: idempotency.UserScope(cmd.UserID), Endpoint: PaymentConfirmEndpoint, Key: key,
			Hash: idempotency.Hash(PaymentConfirmEndpoint, []string{cmd.PaymentID.String(), cmd.AccountID.String(), cmd.Token}, nil),
		}
		var result idempotency.Result
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			result, err = ExecuteIdempotent(ctx, tx, req, func(ctx context.Context) (idempotency.Response, error) {
				return confirmPayment(ctx, tx, cmd)
			})
			return err
		})
		if err != nil {
			return idempotency.Result{}, err
		}
		return result, nil
	}
}

type checkoutConfirmation struct {
	merchant       uuid.UUID
	settlement     uuid.UUID
	amount         int64
	status         string
	checkoutStatus string
	tokenHash      []byte
	now            time.Time
	expires        time.Time
}

func confirmPayment(ctx context.Context, tx pgx.Tx, cmd PaymentConfirmCommand) (idempotency.Response, error) {
	var p checkoutConfirmation
	// L2: serialize all payment transitions before taking the checkout lock.
	err := tx.QueryRow(ctx, `
		SELECT merchant_id, merchant_account_id, amount, status FROM payments.payments
		 WHERE id = $1 FOR UPDATE`, cmd.PaymentID).Scan(&p.merchant, &p.settlement, &p.amount, &p.status)
	if errors.Is(err, pgx.ErrNoRows) {
		return idempotency.Response{}, checkoutNotFound()
	}
	if err != nil {
		return idempotency.Response{}, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT status, token_hash, expires_at, clock_timestamp()
		  FROM payments.checkout_sessions WHERE payment_id = $1 FOR UPDATE`, cmd.PaymentID).
		Scan(&p.checkoutStatus, &p.tokenHash, &p.expires, &p.now); err != nil {
		return idempotency.Response{}, err
	}
	if !payments.MatchesCheckoutToken(p.tokenHash, cmd.Token) {
		return idempotency.Response{}, checkoutNotFound()
	}
	if p.status != "CREATED" || p.checkoutStatus != "ACTIVE" {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "INVALID_STATE", "Checkout is no longer active.")
	}
	if !p.now.Before(p.expires) {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "CHECKOUT_EXPIRED", "Checkout has expired.")
	}

	// L3: sorted account locks also cover the live account ownership checks.
	accounts, err := lockCheckoutAccounts(ctx, tx, cmd.AccountID, p.settlement)
	if err != nil {
		return idempotency.Response{}, err
	}
	buyer, ok := accounts[cmd.AccountID]
	if !ok || buyer.user == nil || *buyer.user != cmd.UserID {
		return idempotency.Response{}, apperror.New(apperror.KindNotFound, "ACCOUNT_NOT_FOUND", "Account not found.")
	}
	shop, ok := accounts[p.settlement]
	if !ok || shop.merchant == nil || *shop.merchant != p.merchant {
		return idempotency.Response{}, errors.New("payment settlement account ownership mismatch")
	}
	if buyer.status != "ACTIVE" || shop.status != "ACTIVE" {
		return finishConfirmation(ctx, tx, cmd, nil, nil, nil, "ACCOUNT_NOT_ACTIVE", "Both accounts must be active.")
	}

	var maxSingle int64
	if err := tx.QueryRow(ctx, `
		SELECT amount FROM limits.limit_rules
		 WHERE currency = 'RUB' AND scope = 'GLOBAL' AND limit_type = 'MAX_SINGLE_OPERATION'
		   AND valid_from <= now() AND (valid_to IS NULL OR valid_to > now())`).Scan(&maxSingle); err != nil {
		return idempotency.Response{}, err
	}
	if p.amount > maxSingle {
		return finishConfirmation(ctx, tx, cmd, nil, nil, nil, "LIMIT_EXCEEDED", "The operation exceeds the limit.")
	}
	counter, err := LockDailyOutgoing(ctx, tx, cmd.UserID, money.RUB)
	if err != nil {
		return idempotency.Response{}, err
	}
	if err := counter.Check(p.amount); errors.Is(err, ErrDailyLimitExceeded) {
		return finishConfirmation(ctx, tx, cmd, nil, nil, nil, "LIMIT_EXCEEDED", "The operation exceeds the daily limit.")
	} else if err != nil {
		return idempotency.Response{}, err
	}
	lg := NewLedger(tx)
	balances, err := lg.Lock(ctx, []uuid.UUID{cmd.AccountID})
	if err != nil {
		return idempotency.Response{}, err
	}
	// L3–L5 can block. Read the wall clock again with those locks held.
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&p.now); err != nil {
		return idempotency.Response{}, err
	}
	if !p.now.Before(p.expires) {
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "CHECKOUT_EXPIRED", "Checkout has expired.")
	}
	if len(balances) != 1 {
		return idempotency.Response{}, errors.New("checkout balance is missing")
	}
	if balances[0].Available < p.amount {
		return finishConfirmation(ctx, tx, cmd, nil, nil, nil, "INSUFFICIENT_FUNDS", "Insufficient available funds.")
	}

	holdID, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	expires := p.now.Add(7 * 24 * time.Hour)
	if err := postCheckoutHold(ctx, tx, lg, cmd, p.amount, holdID, p.now, expires); err != nil {
		return idempotency.Response{}, err
	}
	if err := counter.Consume(ctx, p.amount); err != nil {
		return idempotency.Response{}, err
	}
	return finishConfirmation(ctx, tx, cmd, &holdID, &p.now, &counter.period, "", "")
}

type checkoutAccount struct {
	user, merchant *uuid.UUID
	status         string
}

func lockCheckoutAccounts(ctx context.Context, tx pgx.Tx, buyer, merchant uuid.UUID) (map[uuid.UUID]checkoutAccount, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, user_id, merchant_id, status FROM accounts.accounts
		 WHERE id IN ($1, $2) AND currency = 'RUB' ORDER BY id FOR SHARE`, buyer, merchant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[uuid.UUID]checkoutAccount, 2)
	for rows.Next() {
		var id uuid.UUID
		var acc checkoutAccount
		if err := rows.Scan(&id, &acc.user, &acc.merchant, &acc.status); err != nil {
			return nil, err
		}
		result[id] = acc
	}
	return result, rows.Err()
}

func postCheckoutHold(ctx context.Context, tx pgx.Tx, lg ledger.Poster, cmd PaymentConfirmCommand, amount int64, holdID uuid.UUID, now, expires time.Time) error {
	var available, reserved uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT a.id, r.id FROM ledger.ledger_accounts a JOIN ledger.ledger_accounts r USING (account_id)
		 WHERE a.account_id = $1 AND a.kind = 'AVAILABLE' AND r.kind = 'HOLD'`, cmd.AccountID).
		Scan(&available, &reserved); err != nil {
		return err
	}
	journalID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	entries := []ledger.Entry{
		{LedgerAccountID: available, Type: ledger.Debit, Amount: amount, Currency: "RUB"},
		{LedgerAccountID: reserved, Type: ledger.Credit, Amount: amount, Currency: "RUB"},
	}
	for i := range entries {
		entries[i].ID, err = uuid.NewV7()
		if err != nil {
			return err
		}
	}
	_, err = ledger.WithValidation(lg).Post(ctx, ledger.Command{
		JournalID: journalID, Operation: ledger.OpHoldPlace, ReferenceType: "HOLD", ReferenceID: holdID,
		InitiatedBy: &cmd.UserID, AccountingDate: now.UTC(), Entries: entries,
		Hold: &ledger.HoldAction{
			Action: ledger.HoldPlace, HoldID: holdID, AccountID: cmd.AccountID, Amount: amount,
			Currency: "RUB", ExpiresAt: &expires, ReferenceType: "PAYMENT", ReferenceID: &cmd.PaymentID,
		},
	})
	return err
}

func finishConfirmation(ctx context.Context, tx pgx.Tx, cmd PaymentConfirmCommand, holdID *uuid.UUID, authorizedAt, limitPeriod *time.Time, code, message string) (idempotency.Response, error) {
	status, checkoutStatus, attemptStatus, eventType := "AUTHORIZED", "CONFIRMED", "SUCCEEDED", "payment.authorized"
	if holdID == nil {
		var checkoutActive bool
		if err := tx.QueryRow(ctx, `
			SELECT clock_timestamp() < expires_at FROM payments.checkout_sessions WHERE payment_id = $1`, cmd.PaymentID).
			Scan(&checkoutActive); err != nil {
			return idempotency.Response{}, err
		}
		if !checkoutActive {
			return idempotency.Response{}, apperror.New(apperror.KindConflict, "CHECKOUT_EXPIRED", "Checkout has expired.")
		}
		status, checkoutStatus, attemptStatus, eventType = "FAILED", "FAILED", "FAILED", "payment.failed"
	}
	var version int64
	if err := tx.QueryRow(ctx, `
		UPDATE payments.payments SET status = $2, failure_code = NULLIF($3, ''), hold_id = $4,
		  customer_user_id = $5, customer_account_id = $6,
		  authorized_at = $7, authorized_limit_period = $8, version = version + 1, updated_at = now()
		WHERE id = $1 AND status = 'CREATED' RETURNING version`, cmd.PaymentID, status, code, holdID, cmd.UserID, cmd.AccountID, authorizedAt, limitPeriod).
		Scan(&version); err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE payments.checkout_sessions SET status = $2, customer_user_id = $3,
		  confirmed_at = CASE WHEN $2 = 'CONFIRMED' THEN now() END WHERE payment_id = $1`,
		cmd.PaymentID, checkoutStatus, cmd.UserID); err != nil {
		return idempotency.Response{}, err
	}
	attempt, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	history, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payments.payment_attempts
		  (id, payment_id, attempt_number, operation, status, error_code, actor_id, started_at, finished_at)
		VALUES ($1, $2, 1, 'CONFIRM', $3, NULLIF($4, ''), $5, now(), now())`,
		attempt, cmd.PaymentID, attemptStatus, code, cmd.UserID); err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payments.payment_status_history (id, payment_id, from_status, to_status, reason, changed_by)
		VALUES ($1, $2, 'CREATED', $3, NULLIF($4, ''), $5)`, history, cmd.PaymentID, status, code, cmd.UserID); err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(struct {
		ID     uuid.UUID `json:"id"`
		Status string    `json:"status"`
	}{cmd.PaymentID, status})
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType: "payment", AggregateID: cmd.PaymentID, AggregateVersion: version, Type: eventType, Payload: body,
	}); err != nil {
		return idempotency.Response{}, err
	}
	if holdID == nil {
		return paymentCreateRejection(code, message)
	}
	return idempotency.Response{Status: http.StatusOK, Body: body, ResourceType: "payment", ResourceID: &cmd.PaymentID}, nil
}

func checkoutNotFound() error {
	return apperror.New(apperror.KindNotFound, "CHECKOUT_NOT_FOUND", "Checkout not found.")
}

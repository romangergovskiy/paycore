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
)

const PaymentCancelEndpoint = payments.CancelEndpoint

var errHoldDeadlineCrossed = errors.New("hold deadline crossed during release")

// NewPaymentCanceller expects a merchant identity from a scoped TEST API key.
func NewPaymentCanceller(db beginner) func(context.Context, uuid.UUID, uuid.UUID, string) (idempotency.Result, error) {
	return func(ctx context.Context, merchantID, paymentID uuid.UUID, key string) (idempotency.Result, error) {
		if merchantID == uuid.Nil || paymentID == uuid.Nil {
			return idempotency.Result{}, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid payment request.")
		}
		req := idempotency.Request{Scope: idempotency.MerchantScope(merchantID), Endpoint: PaymentCancelEndpoint, Key: key,
			Hash: idempotency.Hash(PaymentCancelEndpoint, []string{paymentID.String()}, nil)}
		var result idempotency.Result
		run := func() error {
			return RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
				var err error
				result, err = ExecuteIdempotent(ctx, tx, req, func(ctx context.Context) (idempotency.Response, error) {
					return cancelPayment(ctx, tx, paymentID, &merchantID)
				})
				return err
			})
		}
		err := run()
		if errors.Is(err, errHoldDeadlineCrossed) {
			err = run()
		}
		if err != nil {
			return idempotency.Result{}, err
		}
		return result, nil
	}
}

// NewPaymentExpirer rechecks a scheduler candidate under the payment lock.
// False means the candidate was missing, no longer due, or already processed.
func NewPaymentExpirer(db beginner) func(context.Context, uuid.UUID) (bool, error) {
	return func(ctx context.Context, paymentID uuid.UUID) (bool, error) {
		var changed bool
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			response, err := cancelPayment(ctx, tx, paymentID, nil)
			changed = response.ResourceID != nil
			return err
		})
		return err == nil && changed, err
	}
}

func cancelPayment(ctx context.Context, tx pgx.Tx, id uuid.UUID, merchant *uuid.UUID) (idempotency.Response, error) {
	var p authorizedPayment
	p.id = id
	var period *time.Time
	// L2: merchant callers are scoped in SQL, before any checkout or account reads.
	err := tx.QueryRow(ctx, `
  SELECT customer_user_id, customer_account_id, hold_id, status, amount, authorized_limit_period
  FROM payments.payments WHERE id=$1 AND ($2::uuid IS NULL OR merchant_id=$2) FOR UPDATE`, id, merchant).
		Scan(&p.buyer, &p.account, &p.hold, &p.status, &p.amount, &period)
	if errors.Is(err, pgx.ErrNoRows) {
		if merchant == nil {
			return idempotency.Response{}, nil
		}
		return idempotency.Response{}, apperror.New(apperror.KindNotFound, "PAYMENT_NOT_FOUND", "Payment not found.")
	}
	if err != nil {
		return idempotency.Response{}, err
	}

	switch p.status {
	case "CREATED":
		var deadline time.Time
		err := tx.QueryRow(ctx, `SELECT expires_at
   FROM payments.checkout_sessions WHERE payment_id=$1 AND status='ACTIVE' FOR UPDATE`, id).Scan(&deadline)
		if err != nil {
			return idempotency.Response{}, err
		}
		var due bool
		if err := tx.QueryRow(ctx, `SELECT $1::timestamptz <= clock_timestamp()`, deadline).Scan(&due); err != nil {
			return idempotency.Response{}, err
		}
		reason, checkoutStatus := "MERCHANT_CANCELLED", "CANCELLED"
		if due {
			reason, checkoutStatus = "CHECKOUT_EXPIRED", "EXPIRED"
		} else if merchant == nil {
			return idempotency.Response{}, nil
		}
		if _, err := tx.Exec(ctx, `UPDATE payments.checkout_sessions SET status=$2 WHERE payment_id=$1 AND status='ACTIVE'`, id, checkoutStatus); err != nil {
			return idempotency.Response{}, err
		}
		return finishPaymentCancellation(ctx, tx, p, reason)
	case "AUTHORIZED":
		if p.buyer == nil || p.account == nil || p.hold == nil || period == nil {
			return idempotency.Response{}, errors.New("authorized payment is missing customer, hold or limit period")
		}
		var deadline time.Time
		if err := tx.QueryRow(ctx, `SELECT expires_at
    FROM ledger.holds WHERE id=$1 AND reference_type='PAYMENT' AND reference_id=$2
      AND account_id=$3 AND amount=$4 AND currency='RUB' AND status='ACTIVE'`, *p.hold, id, *p.account, p.amount).Scan(&deadline); err != nil {
			return idempotency.Response{}, err
		}
		var due bool
		if err := tx.QueryRow(ctx, `SELECT $1::timestamptz <= clock_timestamp()`, deadline).Scan(&due); err != nil {
			return idempotency.Response{}, err
		}
		if merchant == nil && !due {
			return idempotency.Response{}, nil
		}
		action, err := releasePaymentHold(ctx, tx, p, *period, deadline)
		if err != nil {
			return idempotency.Response{}, err
		}
		reason := "VOIDED"
		if action == ledger.HoldExpire {
			reason = "AUTH_EXPIRED"
		}
		if merchant != nil && action == ledger.HoldRelease {
			attempt, err := uuid.NewV7()
			if err != nil {
				return idempotency.Response{}, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO payments.payment_attempts
    (id,payment_id,attempt_number,operation,status,started_at,finished_at)
    SELECT $1,$2,coalesce(max(attempt_number),0)+1,'VOID','SUCCEEDED',now(),now()
    FROM payments.payment_attempts WHERE payment_id=$2`, attempt, id); err != nil {
				return idempotency.Response{}, err
			}
		}
		return finishPaymentCancellation(ctx, tx, p, reason)
	default:
		if merchant == nil {
			return idempotency.Response{}, nil
		}
		return idempotency.Response{}, apperror.New(apperror.KindConflict, "INVALID_STATE", "Payment cannot be cancelled in its current state.")
	}
}

func releasePaymentHold(ctx context.Context, tx pgx.Tx, p authorizedPayment, period, deadline time.Time) (ledger.HoldOp, error) {
	// L3: only the customer account is needed; releasing to a blocked account
	// is allowed. The ledger gateway enforces the account status matrix.
	var accountID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM accounts.accounts WHERE id=$1 AND user_id=$2 AND currency='RUB' FOR SHARE`,
		*p.account, *p.buyer).Scan(&accountID); err != nil {
		return "", err
	}
	// L4: lock the existing counter, never recreate or modify an old UTC day.
	var sameDay bool
	if err := tx.QueryRow(ctx, `SELECT $1::date = (clock_timestamp() AT TIME ZONE 'UTC')::date`, period).Scan(&sameDay); err != nil {
		return "", err
	}
	if sameDay {
		var used int64
		if err := tx.QueryRow(ctx, `SELECT used_amount FROM limits.limit_counters
   WHERE user_id=$1 AND currency='RUB' AND limit_type='DAILY_OUTGOING' AND period_start=$2 FOR UPDATE`, *p.buyer, period).Scan(&used); err != nil {
			return "", err
		}
		if used < p.amount {
			return "", errors.New("daily outgoing counter is below the authorized principal")
		}
	}
	lg := NewLedger(tx)
	if _, err := lg.Lock(ctx, []uuid.UUID{accountID}); err != nil {
		return "", err
	}
	var held, available uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT h.id,a.id FROM ledger.ledger_accounts h JOIN ledger.ledger_accounts a USING(account_id)
  WHERE h.account_id=$1 AND h.kind='HOLD' AND a.kind='AVAILABLE'`, accountID).Scan(&held, &available); err != nil {
		return "", err
	}
	journal, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	debit, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	credit, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return "", err
	}
	action := ledger.HoldRelease
	if !now.Before(deadline) {
		action = ledger.HoldExpire
	}
	_, err = ledger.WithValidation(lg).Post(ctx, ledger.Command{
		JournalID: journal, Operation: ledger.OpHoldRelease, ReferenceType: "HOLD", ReferenceID: *p.hold, AccountingDate: now.UTC(),
		Entries: []ledger.Entry{{ID: debit, LedgerAccountID: held, Type: ledger.Debit, Amount: p.amount, Currency: "RUB"},
			{ID: credit, LedgerAccountID: available, Type: ledger.Credit, Amount: p.amount, Currency: "RUB"}},
		Hold: &ledger.HoldAction{Action: action, HoldID: *p.hold, AccountID: accountID, Amount: p.amount, Currency: "RUB"},
	})
	if err != nil {
		return "", err
	}
	if action == ledger.HoldRelease {
		var due bool
		if err := tx.QueryRow(ctx, `SELECT $1::timestamptz <= clock_timestamp()`, deadline).Scan(&due); err != nil {
			return "", err
		}
		if due {
			return "", errHoldDeadlineCrossed
		}
	}
	if sameDay {
		tag, err := tx.Exec(ctx, `UPDATE limits.limit_counters SET used_amount=used_amount-$3,updated_at=now()
   WHERE user_id=$1 AND currency='RUB' AND limit_type='DAILY_OUTGOING' AND period_start=$2 AND used_amount >= $3 AND period_start = (clock_timestamp() AT TIME ZONE 'UTC')::date`, *p.buyer, period, p.amount)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() != 1 {
			var stillToday bool
			if err := tx.QueryRow(ctx, `SELECT $1::date = (clock_timestamp() AT TIME ZONE 'UTC')::date`, period).Scan(&stillToday); err != nil {
				return "", err
			}
			if stillToday {
				return "", errors.New("lock-protected daily outgoing counter did not update")
			}
		}
	}
	return action, nil
}

func finishPaymentCancellation(ctx context.Context, tx pgx.Tx, p authorizedPayment, reason string) (idempotency.Response, error) {
	var version int64
	if err := tx.QueryRow(ctx, `UPDATE payments.payments SET status='CANCELLED',cancel_reason=$2,
  updated_at=clock_timestamp(),version=version+1 WHERE id=$1 AND status=$3 RETURNING version`, p.id, reason, p.status).Scan(&version); err != nil {
		return idempotency.Response{}, err
	}
	history, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO payments.payment_status_history(id,payment_id,from_status,to_status,reason)
  VALUES($1,$2,$3,'CANCELLED',$4)`, history, p.id, p.status, reason); err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(struct {
		ID           uuid.UUID `json:"id"`
		Status       string    `json:"status"`
		CancelReason string    `json:"cancel_reason"`
	}{p.id, "CANCELLED", reason})
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType: "payment", AggregateID: p.id, AggregateVersion: version, Type: "payment.cancelled", Payload: body,
	}); err != nil {
		return idempotency.Response{}, err
	}
	return idempotency.Response{Status: http.StatusOK, Body: body, ResourceType: "payment", ResourceID: &p.id}, nil
}

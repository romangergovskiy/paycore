package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
)

func NewPayoutWriter(db beginner) merchants.Payout {
	return func(ctx context.Context, c merchants.PayoutCommand) (idempotency.Result, error) {
		var result idempotency.Result
		if c.UserID == uuid.Nil || c.MerchantID == uuid.Nil || c.Amount < 1 || c.Amount > 100000000000000 {
			return result, merchants.ErrInvalidCommand
		}
		if c.Request.Scope != idempotency.MerchantScope(c.MerchantID) || c.Request.Endpoint != merchants.PayoutEndpoint {
			return result, idempotency.ErrKeyInvalid
		}
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var owner bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM merchants.merchant_members mm JOIN merchants.merchants m ON m.id=mm.merchant_id WHERE mm.merchant_id=$1 AND mm.user_id=$2 AND mm.member_role='OWNER' AND m.status='ACTIVE')`, c.MerchantID, c.UserID).Scan(&owner)
			if err != nil {
				return err
			}
			if !owner {
				return merchants.ErrForbidden
			}
			result, err = ExecuteIdempotent(ctx, tx, c.Request, func(ctx context.Context) (idempotency.Response, error) { return payout(ctx, tx, c) })
			return err
		})
		if err == nil && result.Response.Status == http.StatusCreated {
			result.Response.Body, err = idempotency.CanonicalJSON(result.Response.Body)
		}
		return result, err
	}
}

func payout(ctx context.Context, tx pgx.Tx, c merchants.PayoutCommand) (idempotency.Response, error) {
	var consumed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM merchants.payouts WHERE merchant_id=$1 AND idempotency_key=$2)`, c.MerchantID, c.Request.Key).Scan(&consumed); err != nil {
		return idempotency.Response{}, err
	}
	if consumed {
		return idempotency.Response{}, idempotency.ErrKeyReused
	}
	var account uuid.UUID
	var status string
	err := tx.QueryRow(ctx, `SELECT id,status FROM accounts.accounts WHERE merchant_id=$1 AND account_purpose='MERCHANT_SETTLEMENT' AND currency='RUB' FOR SHARE`, c.MerchantID).Scan(&account, &status)
	if err != nil {
		return idempotency.Response{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	insert := func(state string, failure *string) error {
		_, err := tx.Exec(ctx, `INSERT INTO merchants.payouts(id,merchant_id,account_id,amount,currency,status,failure_code,idempotency_key,requested_by) VALUES($1,$2,$3,$4,'RUB',$5,$6,$7,$8)`, id, c.MerchantID, account, c.Amount, state, failure, c.Request.Key, c.UserID)
		return err
	}
	fail := func(code, message string) (idempotency.Response, error) {
		if err := insert("FAILED", &code); err != nil {
			return idempotency.Response{}, err
		}
		return paymentCreateRejection(code, message)
	}
	if status != "ACTIVE" {
		return fail("ACCOUNT_NOT_ACTIVE", "Account is not active.")
	}
	lg := NewLedger(tx)
	balances, err := lg.Lock(ctx, []uuid.UUID{account})
	if err != nil {
		return idempotency.Response{}, err
	}
	if len(balances) != 1 {
		return idempotency.Response{}, errors.New("missing merchant balance")
	}
	if balances[0].Available < c.Amount {
		return fail("INSUFFICIENT_FUNDS", "Insufficient merchant funds.")
	}
	var debit, credit uuid.UUID
	err = tx.QueryRow(ctx, `SELECT a.id,s.id FROM ledger.ledger_accounts a CROSS JOIN ledger.ledger_accounts s WHERE a.account_id=$1 AND a.kind='AVAILABLE' AND s.system_code='SIM_FUNDING_SOURCE' AND s.currency='RUB'`, account).Scan(&debit, &credit)
	if err != nil {
		return idempotency.Response{}, err
	}
	var ids [3]uuid.UUID
	for i := range ids {
		ids[i], err = uuid.NewV7()
		if err != nil {
			return idempotency.Response{}, err
		}
	}
	var now time.Time
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return idempotency.Response{}, err
	}
	if _, err = tx.Exec(ctx, `SAVEPOINT sp_payout`); err != nil {
		return idempotency.Response{}, err
	}
	_, err = ledger.WithValidation(lg).Post(ctx, ledger.Command{JournalID: ids[0], Operation: ledger.OpPayout, ReferenceType: "PAYOUT", ReferenceID: id, InitiatedBy: &c.UserID, AccountingDate: now.UTC(), Entries: []ledger.Entry{
		{ID: ids[1], LedgerAccountID: debit, Type: ledger.Debit, Amount: c.Amount, Currency: "RUB"},
		{ID: ids[2], LedgerAccountID: credit, Type: ledger.Credit, Amount: c.Amount, Currency: "RUB"},
	}})
	if errors.Is(err, ledger.ErrSystemAccountInsufficient) {
		if _, err = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_payout`); err != nil {
			return idempotency.Response{}, err
		}
		slog.ErrorContext(ctx, "payout source insufficient", "merchant_id", c.MerchantID, "payout_id", id)
		return fail("PAYOUT_SOURCE_INSUFFICIENT", "Payout source is insufficient.")
	}
	if err != nil {
		return idempotency.Response{}, err
	}
	if err = insert("COMPLETED", nil); err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(map[string]any{"id": id, "merchant_id": c.MerchantID, "amount": c.Amount, "currency": "RUB", "status": "COMPLETED"})
	if err != nil {
		return idempotency.Response{}, err
	}
	_, err = InsertOutboxEvent(ctx, tx, outbox.Event{AggregateType: "payout", AggregateID: id, AggregateVersion: 1, Type: "payout.completed", Payload: body})
	return idempotency.Response{Status: http.StatusCreated, Body: body, ResourceType: "payout", ResourceID: &id}, err
}

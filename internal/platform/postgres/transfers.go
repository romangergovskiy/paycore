package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/internal/commissions"
	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
	"github.com/romangergovskiy/paycore/internal/transfers"
	"github.com/romangergovskiy/paycore/pkg/money"
)

func NewTransferWriter(db beginner) transfers.Write {
	return func(ctx context.Context, cmd transfers.Command, req idempotency.Request) (idempotency.Result, error) {
		if err := cmd.Validate(); err != nil {
			return idempotency.Result{}, err
		}
		if req.Scope != idempotency.UserScope(cmd.UserID) || req.Endpoint != transfers.CreateEndpoint {
			return idempotency.Result{}, idempotency.ErrKeyInvalid
		}
		var result idempotency.Result
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			result, err = ExecuteIdempotent(ctx, tx, req, func(ctx context.Context) (idempotency.Response, error) {
				return createTransfer(ctx, tx, cmd, req.Key)
			})
			return err
		})
		return result, err
	}
}

type transferAccount struct {
	id             uuid.UUID
	owner          uuid.UUID
	currency       money.Currency
	status         string
	currencyActive bool
}

type transferRequest struct {
	cmd transfers.Command
	key string
}

func createTransfer(ctx context.Context, tx pgx.Tx, cmd transfers.Command, key string) (idempotency.Response, error) {
	var seen bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM transfers.transfers WHERE initiated_by = $1 AND idempotency_key = $2
		)`, cmd.UserID, key).Scan(&seen); err != nil {
		return idempotency.Response{}, err
	}
	if seen {
		return idempotency.Response{}, idempotency.ErrKeyReused
	}
	if cmd.Currency != money.RUB {
		return rejectTransfer(http.StatusUnprocessableEntity, "CURRENCY_NOT_SUPPORTED", "Only RUB is supported.")
	}

	// L3. Compatible shared locks serialize status changes but allow independent
	// transfers to proceed until they reach a contested quota or balance.
	sender, receiver, err := lockTransferAccounts(ctx, tx, cmd)
	if errors.Is(err, transfers.ErrNotFound) {
		return rejectTransfer(http.StatusNotFound, "ACCOUNT_NOT_FOUND", "Transfer account not found.")
	}
	if err != nil {
		return idempotency.Response{}, err
	}
	if cmd.Currency != sender.currency || cmd.Currency != receiver.currency {
		// With mixed currencies there is no valid transfer row: both account FKs
		// must refer to the same currency. Cache the HTTP rejection only.
		return rejectTransfer(http.StatusUnprocessableEntity, "CURRENCY_MISMATCH", "Both accounts must match the transfer currency.")
	}
	if !sender.currencyActive || !receiver.currencyActive {
		return rejectTransfer(http.StatusUnprocessableEntity, "CURRENCY_NOT_SUPPORTED", "The transfer currency is disabled.")
	}
	id, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	transfer := transfers.Transfer{
		ID: id, Sender: cmd.Sender, Receiver: cmd.Receiver, Amount: cmd.Amount,
		Currency: cmd.Currency, Description: cmd.Description,
	}
	request := transferRequest{cmd: cmd, key: key}
	if sender.status != "ACTIVE" || receiver.status != "ACTIVE" {
		return failTransfer(ctx, tx, request, transfer, nil, "ACCOUNT_NOT_ACTIVE", "Both accounts must be active.")
	}

	var maxSingle int64
	var effective, accountingDate time.Time
	err = tx.QueryRow(ctx, `
		SELECT amount, now(), (now() AT TIME ZONE 'UTC')::date
		  FROM limits.limit_rules
		 WHERE limit_type = 'MAX_SINGLE_OPERATION' AND scope = 'GLOBAL' AND currency = $1
		   AND valid_from <= now() AND (valid_to IS NULL OR now() < valid_to)
	`, cmd.Currency).Scan(&maxSingle, &effective, &accountingDate)
	if err != nil {
		return idempotency.Response{}, fmt.Errorf("lookup transfer limit: %w", err)
	}
	if cmd.Amount > maxSingle {
		return failTransfer(ctx, tx, request, transfer, nil, "LIMIT_EXCEEDED", "Single operation limit exceeded.")
	}

	kind := commissions.TransferP2P
	if receiver.owner == sender.owner {
		kind = commissions.TransferOwn
	}
	tariff, err := FindCommissionTariff(ctx, tx, kind, cmd.Currency, nil, effective)
	if err != nil {
		return idempotency.Response{}, err
	}
	principal, err := money.FromMinor(cmd.Amount, cmd.Currency)
	if err != nil {
		return idempotency.Response{}, err
	}
	fee, err := tariff.Fee(principal)
	if err != nil {
		return idempotency.Response{}, err
	}
	transfer.FeeAmount = fee.Amount()
	if transfer.FeeAmount > ledger.MaxAmount-cmd.Amount {
		return failTransfer(ctx, tx, request, transfer, &tariff.ID, "LIMIT_EXCEEDED", "Principal and fee exceed the entry limit.")
	}

	// L4. Only outgoing P2P principal counts against the daily quota.
	var daily *DailyLimitCounter
	if kind == commissions.TransferP2P {
		daily, err = LockDailyOutgoing(ctx, tx, cmd.UserID, cmd.Currency)
		if err != nil {
			return idempotency.Response{}, err
		}
		if err = daily.Check(cmd.Amount); errors.Is(err, ErrDailyLimitExceeded) {
			return failTransfer(ctx, tx, request, transfer, &tariff.ID, "LIMIT_EXCEEDED", "Daily outgoing limit exceeded.")
		} else if err != nil {
			return idempotency.Response{}, err
		}
	}

	// L5. The ledger gateway sorts both balance rows and returns current balances.
	lg := NewLedger(tx)
	snapshots, err := lg.Lock(ctx, []uuid.UUID{cmd.Sender, cmd.Receiver})
	if err != nil {
		return idempotency.Response{}, err
	}
	senderAvailable, err := transferSenderAvailable(snapshots, cmd.Sender, cmd.Currency)
	if err != nil {
		return idempotency.Response{}, err
	}
	if senderAvailable < cmd.Amount+transfer.FeeAmount {
		return failTransfer(ctx, tx, request, transfer, &tariff.ID, "INSUFFICIENT_FUNDS", "Insufficient funds on the account.")
	}
	if err := postTransfer(ctx, tx, lg, transfer, cmd.UserID, accountingDate); err != nil {
		return idempotency.Response{}, err
	}

	// L8. Revisit the already locked quota row; every write commits with L1.
	if daily != nil {
		if err := daily.Consume(ctx, cmd.Amount); err != nil {
			return idempotency.Response{}, err
		}
	}
	transfer.Status = "COMPLETED"
	if err := insertTransfer(ctx, tx, request, &transfer, &tariff.ID); err != nil {
		return idempotency.Response{}, err
	}
	event, err := json.Marshal(struct {
		ID        uuid.UUID      `json:"id"`
		Sender    uuid.UUID      `json:"sender_account_id"`
		Receiver  uuid.UUID      `json:"receiver_account_id"`
		Amount    int64          `json:"amount"`
		Currency  money.Currency `json:"currency"`
		FeeAmount int64          `json:"fee_amount"`
	}{transfer.ID, transfer.Sender, transfer.Receiver, transfer.Amount, transfer.Currency, transfer.FeeAmount})
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType: "transfer", AggregateID: transfer.ID, Type: "transfer.completed", Payload: event,
	}); err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(transfer)
	return idempotency.Response{Status: http.StatusCreated, Body: body, ResourceType: "transfer", ResourceID: &transfer.ID}, err
}

func lockTransferAccounts(ctx context.Context, tx pgx.Tx, cmd transfers.Command) (transferAccount, transferAccount, error) {
	var sender, receiver transferAccount
	rows, err := tx.Query(ctx, `
		SELECT a.id, a.user_id, a.currency, a.status, c.is_active
		  FROM accounts.accounts a
		  JOIN accounts.currencies c ON c.code = a.currency
		 WHERE a.id IN ($1, $2) AND a.user_id IS NOT NULL AND (a.id <> $1 OR a.user_id = $3)
		 ORDER BY a.id FOR SHARE OF a
	`, cmd.Sender, cmd.Receiver, cmd.UserID)
	if err != nil {
		return sender, receiver, err
	}
	defer rows.Close()
	for rows.Next() {
		var row transferAccount
		if err := rows.Scan(&row.id, &row.owner, &row.currency, &row.status, &row.currencyActive); err != nil {
			return sender, receiver, err
		}
		if row.id == cmd.Sender {
			sender = row
		} else {
			receiver = row
		}
	}
	if err := rows.Err(); err != nil {
		return sender, receiver, err
	}
	if sender.id == uuid.Nil || receiver.id == uuid.Nil {
		return sender, receiver, transfers.ErrNotFound
	}
	return sender, receiver, nil
}

func transferSenderAvailable(snapshots []ledger.BalanceSnapshot, sender uuid.UUID, currency money.Currency) (int64, error) {
	if len(snapshots) == 2 && snapshots[0].Currency == string(currency) && snapshots[1].Currency == string(currency) {
		for _, snapshot := range snapshots {
			if snapshot.AccountID == sender {
				return snapshot.Available, nil
			}
		}
	}
	return 0, errors.New("transfer: invalid ledger balance snapshots")
}

func postTransfer(ctx context.Context, tx pgx.Tx, lg ledger.Poster, transfer transfers.Transfer, actor uuid.UUID, date time.Time) error {
	var sender, receiver uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT s.id, r.id FROM ledger.ledger_accounts s CROSS JOIN ledger.ledger_accounts r
		WHERE s.account_id = $1 AND s.kind = 'AVAILABLE'
		  AND r.account_id = $2 AND r.kind = 'AVAILABLE'
	`, transfer.Sender, transfer.Receiver).Scan(&sender, &receiver)
	if err != nil {
		return err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	entries := []ledger.Entry{
		{LedgerAccountID: sender, Type: ledger.Debit, Amount: transfer.Amount + transfer.FeeAmount, Currency: string(transfer.Currency)},
		{LedgerAccountID: receiver, Type: ledger.Credit, Amount: transfer.Amount, Currency: string(transfer.Currency)},
	}
	if transfer.FeeAmount > 0 {
		var feeAccount uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM ledger.ledger_accounts
			WHERE owner_type = 'SYSTEM' AND system_code = 'FEE_INCOME_TRANSFERS' AND currency = $1
		`, transfer.Currency).Scan(&feeAccount)
		if err != nil {
			return err
		}
		entries = append(entries, ledger.Entry{
			LedgerAccountID: feeAccount, Type: ledger.Credit, Amount: transfer.FeeAmount, Currency: string(transfer.Currency),
		})
	}
	for i := range entries {
		entries[i].ID, err = uuid.NewV7()
		if err != nil {
			return err
		}
	}
	_, err = ledger.WithValidation(lg).Post(ctx, ledger.Command{
		JournalID: id, Operation: ledger.OpTransfer, ReferenceType: "TRANSFER", ReferenceID: transfer.ID,
		InitiatedBy: &actor, AccountingDate: date, Entries: entries,
	})
	return err
}

func insertTransfer(ctx context.Context, tx pgx.Tx, request transferRequest, transfer *transfers.Transfer, tariff *uuid.UUID) error {
	err := tx.QueryRow(ctx, `
		INSERT INTO transfers.transfers (
		    id, initiated_by, sender_account_id, receiver_account_id, amount, currency, fee_amount,
		    fee_tariff_id, status, failure_code, idempotency_key, description, completed_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12,
		          CASE WHEN $9 = 'COMPLETED' THEN now() END)
		RETURNING created_at, completed_at
	`, transfer.ID, request.cmd.UserID, transfer.Sender, transfer.Receiver, transfer.Amount, transfer.Currency,
		transfer.FeeAmount, tariff, transfer.Status, transfer.FailureCode, request.key, transfer.Description).
		Scan(&transfer.CreatedAt, &transfer.CompletedAt)
	if uniqueConstraint(err, "uq_transfers_initiator_key") {
		return idempotency.ErrKeyReused
	}
	if err != nil {
		return fmt.Errorf("insert transfer: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO transfers.transfer_status_history (transfer_id, status) VALUES ($1, $2)
	`, transfer.ID, transfer.Status); err != nil {
		return fmt.Errorf("insert transfer history: %w", err)
	}
	return nil
}

func failTransfer(ctx context.Context, tx pgx.Tx, request transferRequest, transfer transfers.Transfer, tariff *uuid.UUID, code, message string) (idempotency.Response, error) {
	transfer.Status, transfer.FailureCode = "FAILED", &code
	if err := insertTransfer(ctx, tx, request, &transfer, tariff); err != nil {
		return idempotency.Response{}, err
	}
	response, err := rejectTransfer(http.StatusUnprocessableEntity, code, message)
	response.ResourceType, response.ResourceID = "transfer", &transfer.ID
	return response, err
}

func rejectTransfer(status int, code, message string) (idempotency.Response, error) {
	body, err := json.Marshal(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{code, message})
	return idempotency.Response{Status: status, Body: body}, err
}

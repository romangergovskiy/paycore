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

	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
	"github.com/romangergovskiy/paycore/internal/simulator"
)

func NewSimulatorTopupWriter(db beginner) simulator.WriteTopup {
	return func(ctx context.Context, cmd simulator.Topup, req idempotency.Request) (idempotency.Result, error) {
		var result idempotency.Result
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			result, err = ExecuteIdempotent(ctx, tx, req, func(ctx context.Context) (idempotency.Response, error) {
				return simulateTopup(ctx, tx, cmd, req.Key)
			})
			return err
		})
		return result, err
	}
}

func simulateTopup(ctx context.Context, tx pgx.Tx, cmd simulator.Topup, key string) (idempotency.Response, error) {
	var (
		consumed                bool
		status, accountCurrency string
		period                  time.Time
	)
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM simulator.test_topups WHERE user_id = $1 AND idempotency_key = $2)`,
		cmd.UserID, key).Scan(&consumed); err != nil {
		return idempotency.Response{}, err
	}
	if consumed {
		return idempotency.Response{}, idempotency.ErrKeyReused
	}
	if cmd.Currency != "RUB" {
		return topupRejection(http.StatusUnprocessableEntity, "CURRENCY_NOT_SUPPORTED", "Only RUB is supported.")
	}
	// L3. Keep the customer account stable against admin status writes.
	err := tx.QueryRow(ctx, `
		SELECT status, currency, (now() AT TIME ZONE 'UTC')::date
		  FROM accounts.accounts WHERE id = $1 AND user_id = $2 FOR SHARE`,
		cmd.AccountID, cmd.UserID).Scan(&status, &accountCurrency, &period)
	if errors.Is(err, pgx.ErrNoRows) {
		return topupRejection(http.StatusNotFound, "ACCOUNT_NOT_FOUND", "Account not found.")
	}
	if err != nil {
		return idempotency.Response{}, err
	}
	if accountCurrency != cmd.Currency {
		return topupRejection(http.StatusUnprocessableEntity, "CURRENCY_MISMATCH", "Account currency does not match the top-up.")
	}

	id, err := uuid.NewV7()
	if err != nil {
		return idempotency.Response{}, err
	}
	if status != "ACTIVE" {
		return failTopup(ctx, tx, cmd, id, key, "ACCOUNT_NOT_ACTIVE", "Account is not active.")
	}
	single, daily, err := topupLimits(ctx, tx, cmd.Currency)
	if err != nil {
		return idempotency.Response{}, err
	}
	if cmd.Amount > single {
		return failTopup(ctx, tx, cmd, id, key, "LIMIT_EXCEEDED", "Single top-up limit exceeded.")
	}

	// L4. The counter serializes top-ups for this user across all their accounts.
	used, err := lockTopupCounter(ctx, tx, cmd, period)
	if err != nil {
		return idempotency.Response{}, err
	}
	if exceedsDailyTopup(used, cmd.Amount, daily) {
		return failTopup(ctx, tx, cmd, id, key, "LIMIT_EXCEEDED", "Daily top-up limit exceeded.")
	}
	if err := postTopup(ctx, tx, cmd, id, period); err != nil {
		return idempotency.Response{}, err
	}
	// L8. This update revisits the already locked L4 row.
	if _, err := tx.Exec(ctx, `
		UPDATE limits.limit_counters SET used_amount = used_amount + $4, updated_at = now()
		WHERE user_id = $1 AND currency = $2 AND period_start = $3 AND limit_type = 'DAILY_SIM_TOPUP'`,
		cmd.UserID, cmd.Currency, period, cmd.Amount); err != nil {
		return idempotency.Response{}, err
	}
	if err := insertTopup(ctx, tx, cmd, id, key, nil); err != nil {
		return idempotency.Response{}, err
	}
	body, err := json.Marshal(struct {
		ID        uuid.UUID `json:"id"`
		AccountID uuid.UUID `json:"account_id"`
		Amount    int64     `json:"amount"`
		Currency  string    `json:"currency"`
		Status    string    `json:"status"`
	}{id, cmd.AccountID, cmd.Amount, cmd.Currency, "COMPLETED"})
	if err != nil {
		return idempotency.Response{}, err
	}
	if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType: "test_topup", AggregateID: id, Type: "simulator.topup.completed", Payload: body,
	}); err != nil {
		return idempotency.Response{}, err
	}
	return idempotency.Response{Status: http.StatusCreated, Body: body, ResourceType: "test_topup", ResourceID: &id}, nil
}

func topupLimits(ctx context.Context, tx pgx.Tx, currency string) (int64, int64, error) {
	var single, daily *int64
	err := tx.QueryRow(ctx, `
		SELECT max(amount) FILTER (WHERE limit_type = 'MAX_SINGLE_OPERATION'),
		       max(amount) FILTER (WHERE limit_type = 'DAILY_SIM_TOPUP')
		  FROM limits.limit_rules
		 WHERE currency = $1 AND scope = 'GLOBAL'
		   AND valid_from <= now() AND (valid_to IS NULL OR valid_to > now())`,
		currency).Scan(&single, &daily)
	if err != nil {
		return 0, 0, err
	}
	if single == nil || daily == nil {
		return 0, 0, fmt.Errorf("simulator: missing active top-up limits for %s", currency)
	}
	return *single, *daily, nil
}

func exceedsDailyTopup(used, amount, daily int64) bool {
	return used > daily || amount > daily-used
}

func lockTopupCounter(ctx context.Context, tx pgx.Tx, cmd simulator.Topup, period time.Time) (int64, error) {
	if _, err := tx.Exec(ctx, `
		INSERT INTO limits.limit_counters (user_id, currency, limit_type, period_start)
		VALUES ($1, $2, 'DAILY_SIM_TOPUP', $3) ON CONFLICT DO NOTHING`,
		cmd.UserID, cmd.Currency, period); err != nil {
		return 0, err
	}
	var used int64
	err := tx.QueryRow(ctx, `
		SELECT used_amount FROM limits.limit_counters
		WHERE user_id = $1 AND currency = $2 AND period_start = $3 AND limit_type = 'DAILY_SIM_TOPUP' FOR UPDATE`,
		cmd.UserID, cmd.Currency, period).Scan(&used)
	return used, err
}

func postTopup(ctx context.Context, tx pgx.Tx, cmd simulator.Topup, id uuid.UUID, period time.Time) error {
	lg := NewLedger(tx)
	if _, err := lg.Lock(ctx, []uuid.UUID{cmd.AccountID}); err != nil {
		return err
	}
	var source, target uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT s.id, a.id FROM ledger.ledger_accounts s CROSS JOIN ledger.ledger_accounts a
		WHERE s.system_code = 'SIM_FUNDING_SOURCE' AND s.currency = $1
		  AND a.account_id = $2 AND a.kind = 'AVAILABLE'`, cmd.Currency, cmd.AccountID).Scan(&source, &target)
	if err != nil {
		return err
	}
	var ids [3]uuid.UUID
	for i := range ids {
		ids[i], err = uuid.NewV7()
		if err != nil {
			return err
		}
	}
	_, err = lg.Post(ctx, ledger.Command{
		JournalID: ids[0], Operation: ledger.OpSimTopup, ReferenceType: "SIM_TOPUP", ReferenceID: id,
		InitiatedBy: &cmd.UserID, AccountingDate: period,
		Entries: []ledger.Entry{
			{ID: ids[1], LedgerAccountID: source, Type: ledger.Debit, Amount: cmd.Amount, Currency: cmd.Currency},
			{ID: ids[2], LedgerAccountID: target, Type: ledger.Credit, Amount: cmd.Amount, Currency: cmd.Currency},
		},
	})
	return err
}

func insertTopup(ctx context.Context, tx pgx.Tx, cmd simulator.Topup, id uuid.UUID, key string, failure *string) error {
	status := "COMPLETED"
	if failure != nil {
		status = "FAILED"
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO simulator.test_topups
		    (id, user_id, account_id, currency, amount, status, failure_code, idempotency_key, initiated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $2)`, id, cmd.UserID, cmd.AccountID, cmd.Currency,
		cmd.Amount, status, failure, key)
	if uniqueConstraint(err, "uq_simulator_topup_user_key") {
		return idempotency.ErrKeyReused
	}
	return err
}

func failTopup(ctx context.Context, tx pgx.Tx, cmd simulator.Topup, id uuid.UUID, key, code, message string) (idempotency.Response, error) {
	if err := insertTopup(ctx, tx, cmd, id, key, &code); err != nil {
		return idempotency.Response{}, err
	}
	response, err := topupRejection(http.StatusUnprocessableEntity, code, message)
	response.ResourceType, response.ResourceID = "test_topup", &id
	return response, err
}

func topupRejection(status int, code, message string) (idempotency.Response, error) {
	body, err := json.Marshal(simulator.Rejection{Code: code, Message: message})
	return idempotency.Response{Status: status, Body: body}, err
}

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/pkg/money"
)

const (
	dailyOutgoing = "DAILY_OUTGOING"
	dailySimTopup = "DAILY_SIM_TOPUP"
)

var (
	ErrDailyLimitExceeded = errors.New("daily limit exceeded")
	ErrInvalidDailyAmount = errors.New("daily limit requires a positive amount")
)

// DailyLimitCounter is bound to the transaction holding the L4 row lock.
// Callers acquire L3 before locking the counter and finish money writes in
// the same transaction. The period is the PostgreSQL transaction day in UTC.
type DailyLimitCounter struct {
	tx       pgx.Tx
	userID   uuid.UUID
	currency money.Currency
	kind     string
	period   time.Time
	limit    int64
	used     int64
}

// LockDailyOutgoing is for P2P transfers and payment authorizations.
// Consume the principal only. Transfers between the same owner's accounts
// skip this counter.
func LockDailyOutgoing(ctx context.Context, tx pgx.Tx, userID uuid.UUID, currency money.Currency) (*DailyLimitCounter, error) {
	limit, err := dailyOutgoingLimit(ctx, tx, currency)
	if err != nil {
		return nil, err
	}
	return lockDailyLimit(ctx, tx, userID, currency, dailyOutgoing, limit)
}

func dailyOutgoingLimit(ctx context.Context, tx pgx.Tx, currency money.Currency) (int64, error) {
	var limit int64
	err := tx.QueryRow(ctx, `
		SELECT amount FROM limits.limit_rules
		WHERE currency = $1 AND scope = 'GLOBAL' AND limit_type = 'DAILY_OUTGOING'
		  AND valid_from <= now() AND (valid_to IS NULL OR valid_to > now())`, currency).Scan(&limit)
	if err != nil {
		return 0, fmt.Errorf("lookup daily outgoing limit: %w", err)
	}
	return limit, nil
}

func lockDailyLimit(ctx context.Context, tx pgx.Tx, userID uuid.UUID, currency money.Currency, kind string, limit int64) (*DailyLimitCounter, error) {
	if _, err := tx.Exec(ctx, `
		INSERT INTO limits.limit_counters (user_id, currency, limit_type, period_start)
		VALUES ($1, $2, $3, (now() AT TIME ZONE 'UTC')::date) ON CONFLICT DO NOTHING`,
		userID, currency, kind); err != nil {
		return nil, fmt.Errorf("initialize daily limit counter: %w", err)
	}
	counter := &DailyLimitCounter{tx: tx, userID: userID, currency: currency, kind: kind, limit: limit}
	err := tx.QueryRow(ctx, `
		SELECT period_start, used_amount FROM limits.limit_counters
		WHERE user_id = $1 AND currency = $2 AND limit_type = $3
		  AND period_start = (now() AT TIME ZONE 'UTC')::date FOR UPDATE`,
		userID, currency, kind).Scan(&counter.period, &counter.used)
	if err != nil {
		return nil, fmt.Errorf("lock daily limit counter: %w", err)
	}
	return counter, nil
}

func (c *DailyLimitCounter) Check(amount int64) error {
	if amount <= 0 {
		return ErrInvalidDailyAmount
	}
	if exceedsDailyLimit(c.used, amount, c.limit) {
		return ErrDailyLimitExceeded
	}
	return nil
}

// Consume revisits the L4 row at L8. Check also allows rejecting an operation
// before taking L5 or writing a journal.
func (c *DailyLimitCounter) Consume(ctx context.Context, amount int64) error {
	if err := c.Check(amount); err != nil {
		return err
	}
	// The WHERE predicates also make the bound hold if the caller obtains a
	// second handle to this same row in the same transaction.
	err := c.tx.QueryRow(ctx, `
		UPDATE limits.limit_counters SET used_amount = used_amount + $5, updated_at = now()
		WHERE user_id = $1 AND currency = $2 AND limit_type = $3 AND period_start = $4
		  AND used_amount <= $6::bigint - $5::bigint
		RETURNING used_amount`, c.userID, c.currency, c.kind, c.period, amount, c.limit).Scan(&c.used)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDailyLimitExceeded
	}
	if err != nil {
		return fmt.Errorf("consume daily limit: %w", err)
	}
	return nil
}

func exceedsDailyLimit(used, amount, limit int64) bool {
	return used > limit || amount > limit-used
}

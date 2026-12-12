package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/internal/commissions"
	"github.com/romangergovskiy/paycore/internal/platform/config"
	"github.com/romangergovskiy/paycore/pkg/money"
)

func TestCommissionTariffsPostgres(t *testing.T) {
	ctx, c := startMigratedWith(t, func(ctx context.Context, dsn string) error { return UpTo(ctx, dsn, 10) })
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	merchant := insertMerchant(t, ctx, owner)
	if err := Up(ctx, c.owner); err != nil {
		t.Fatalf("upgrade Stage C schema: %v", err)
	}
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)

	var effective, switchAt time.Time
	if err := owner.QueryRow(ctx, "SELECT now(), now() + interval '1 day'").Scan(&effective, &switchAt); err != nil {
		t.Fatal(err)
	}
	mustFail(t, ctx, app, "UPDATE commissions.commission_tariffs SET rate_bp = 0")
	mustFail(t, ctx, owner, "UPDATE commissions.commission_tariffs SET rate_bp = 0 WHERE operation_type = 'PAYMENT'")
	mustFail(t, ctx, owner, "DELETE FROM commissions.commission_tariffs WHERE operation_type = 'PAYMENT'")
	mustFail(t, ctx, owner, "TRUNCATE commissions.commission_tariffs")
	if _, err := owner.Exec(ctx, "UPDATE commissions.commission_tariffs SET valid_to = $1 WHERE operation_type = 'PAYMENT'", switchAt); err != nil {
		t.Fatal(err)
	}
	const insert = `
		INSERT INTO commissions.commission_tariffs
		    (id, tariff_code, version, operation_type, merchant_id, currency, rate_bp,
		     fixed_amount, min_amount, max_amount, rounding_mode, valid_from)
		VALUES ($1, $2, $3, 'PAYMENT', $4, 'RUB', $5, 0, 0, 50000, 'HALF_UP', $6)`
	mustFail(t, ctx, owner, insert, mustNewID(t), "RUB_MERCHANT", 1, merchant, 125, effective.Add(-time.Hour))
	// The prior version is still effective a microsecond before the switch.
	mustFail(t, ctx, owner, insert, mustNewID(t), "RUB_PAYMENT", 2, nil, 175, switchAt.Add(-time.Microsecond))
	if _, err := owner.Exec(ctx, insert, mustNewID(t), "RUB_PAYMENT", 2, nil, 175, switchAt); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, insert, mustNewID(t), "RUB_MERCHANT", 1, merchant, 125, switchAt); err != nil {
		t.Fatal(err)
	}
	tx, err := app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	baseline, err := FindCommissionTariff(ctx, tx, commissions.Payment, money.RUB, &merchant, effective)
	if err != nil || baseline.RateBP != 150 {
		t.Fatalf("merchant fallback = %+v, %v", baseline, err)
	}
	baseNext, err := FindCommissionTariff(ctx, tx, commissions.Payment, money.RUB, nil, switchAt)
	if err != nil || baseNext.RateBP != 175 || baseNext.ID == baseline.ID {
		t.Fatalf("next version = %+v, %v", baseNext, err)
	}
	override, err := FindCommissionTariff(ctx, tx, commissions.Payment, money.RUB, &merchant, switchAt)
	if err != nil || override.RateBP != 125 || override.ID == baseNext.ID {
		t.Fatalf("merchant override = %+v, %v", override, err)
	}
	if _, err := FindCommissionTariff(ctx, tx, commissions.Payment, "USD", nil, effective); !errors.Is(err, commissions.ErrNoTariff) {
		t.Fatalf("missing tariff: %v", err)
	}
}

func TestDailyOutgoingPostgres(t *testing.T) {
	ctx, c := startMigrated(t)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	user := insertUser(t, ctx, owner)
	pool, err := Open(ctx, config.Postgres{DSN: c.app, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	spend := func(amount int64, after func() error) error {
		return RetryTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				SELECT set_config('TimeZone', CASE
				    WHEN EXTRACT(HOUR FROM now() AT TIME ZONE 'UTC') < 12 THEN 'Etc/GMT+12'
				    ELSE 'Pacific/Kiritimati' END, true)`); err != nil {
				return err
			}
			counter, err := LockDailyOutgoing(ctx, tx, user, money.RUB)
			if err != nil {
				return err
			}
			if err := counter.Consume(ctx, amount); err != nil {
				return err
			}
			return after()
		})
	}
	probe := errors.New("abort after consuming the limit")
	if err := spend(10_000_000, func() error { return probe }); !errors.Is(err, probe) {
		t.Fatalf("rollback: %v", err)
	}

	// Prior UTC usage and today’s simulator usage must leave outgoing quota untouched.
	if _, err := owner.Exec(ctx, `
		INSERT INTO limits.limit_counters (user_id, currency, limit_type, period_start, used_amount)
		VALUES ($1, 'RUB', 'DAILY_OUTGOING', (now() AT TIME ZONE 'UTC')::date - 1, 10000000),
		       ($1, 'RUB', 'DAILY_SIM_TOPUP', (now() AT TIME ZONE 'UTC')::date, 10000000)`, user); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			results <- spend(6_000_000, func() error { return nil })
		}()
	}
	close(start)
	a, b := <-results, <-results
	if !((a == nil && errors.Is(b, ErrDailyLimitExceeded)) || (b == nil && errors.Is(a, ErrDailyLimitExceeded))) {
		t.Fatalf("concurrent outgoing quota: %v, %v", a, b)
	}
	if err := spend(4_000_000, func() error { return nil }); err != nil {
		t.Fatalf("exact quota boundary: %v", err)
	}
	if err := spend(1, func() error { return nil }); !errors.Is(err, ErrDailyLimitExceeded) {
		t.Fatalf("one minor unit over quota: %v", err)
	}
	var used int64
	if err := app.QueryRow(ctx, `
		SELECT used_amount FROM limits.limit_counters
		WHERE user_id = $1 AND limit_type = 'DAILY_OUTGOING'
		  AND period_start = (now() AT TIME ZONE 'UTC')::date`, user).Scan(&used); err != nil || used != 10_000_000 {
		t.Fatalf("outgoing used = %d, %v", used, err)
	}
	assertLedgerInvariants(t, ctx, app)
}

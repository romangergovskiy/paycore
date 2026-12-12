package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/internal/commissions"
	"github.com/romangergovskiy/paycore/pkg/money"
)

// FindCommissionTariff reads the applicable version in the caller's transaction.
// A payment prefers the merchant tariff at the same effective time.
func FindCommissionTariff(ctx context.Context, tx pgx.Tx, operation commissions.Operation, currency money.Currency, merchant *uuid.UUID, at time.Time) (commissions.Tariff, error) {
	var tariff commissions.Tariff
	err := tx.QueryRow(ctx, `
		SELECT id, operation_type, currency, rate_bp, fixed_amount, min_amount, max_amount, rounding_mode
		  FROM commissions.commission_tariffs
		 WHERE operation_type = $1 AND currency = $2
		   AND (merchant_id IS NULL OR merchant_id = $3)
		   AND valid_from <= $4 AND (valid_to IS NULL OR $4 < valid_to)
		 ORDER BY merchant_id IS NOT NULL DESC
		 LIMIT 1`, operation, currency, merchant, at).Scan(
		&tariff.ID, &tariff.Operation, &tariff.Currency, &tariff.RateBP,
		&tariff.FixedAmount, &tariff.MinAmount, &tariff.MaxAmount, &tariff.RoundingMode)
	if errors.Is(err, pgx.ErrNoRows) {
		return commissions.Tariff{}, commissions.ErrNoTariff
	}
	if err != nil {
		return commissions.Tariff{}, fmt.Errorf("lookup commission tariff: %w", err)
	}
	return tariff, nil
}

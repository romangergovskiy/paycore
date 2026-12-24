package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type paymentExpiryDB interface {
	beginner
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

const paymentExpiryBatchSize = 100

// ExpireDuePayments processes up to one batch per expiry type. Discovery
// does not hold row locks; each candidate rechecks its state in its own
// transaction. Concurrent workers may pick the same candidate safely.
func ExpireDuePayments(ctx context.Context, db paymentExpiryDB) (int, error) {
	expire := NewPaymentExpirer(db)
	n := 0
	var result error
	for _, query := range []string{
		`SELECT payment_id FROM payments.checkout_sessions
   WHERE status='ACTIVE' AND expires_at <= now() ORDER BY expires_at,payment_id LIMIT $1`,
		`SELECT reference_id FROM ledger.holds WHERE status='ACTIVE' AND reference_type='PAYMENT'
   AND expires_at <= now() ORDER BY expires_at,reference_id LIMIT $1`,
	} {
		rows, err := db.Query(ctx, query, paymentExpiryBatchSize)
		if err != nil {
			return n, errors.Join(result, err)
		}
		candidates, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return n, errors.Join(result, err)
		}
		for _, id := range candidates {
			if err := ctx.Err(); err != nil {
				return n, errors.Join(result, err)
			}
			changed, err := expire(ctx, id)
			if err != nil {
				result = errors.Join(result, fmt.Errorf("expire payment %s: %w", id, err))
				continue
			}
			if changed {
				n++
			}
		}
	}
	return n, result
}

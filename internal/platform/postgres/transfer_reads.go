package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/romangergovskiy/paycore/internal/transfers"
)

type TransferReader struct {
	db interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
		QueryRow(context.Context, string, ...any) pgx.Row
	}
}

func NewTransferReader(db *pgxpool.Pool) *TransferReader {
	return &TransferReader{db: db}
}

// Visibility is identical for direct reads, list rows and pagination anchors.
const visibleTransfers = `
	FROM transfers.transfers t
	WHERE (t.initiated_by = $1 OR (t.status = 'COMPLETED' AND EXISTS (
	    SELECT 1 FROM accounts.accounts a WHERE a.id = t.receiver_account_id AND a.user_id = $1
	)))`

const transferColumns = `t.id, t.sender_account_id, t.receiver_account_id, t.amount, t.currency,
	t.fee_amount, t.status, t.failure_code, t.description, t.created_at, t.completed_at`

func (r *TransferReader) Get(ctx context.Context, userID, id uuid.UUID) (transfers.Transfer, error) {
	out, err := scanTransfer(r.db.QueryRow(ctx, "SELECT "+transferColumns+visibleTransfers+" AND t.id = $2", userID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return out, transfers.ErrNotFound
	}
	return out, err
}

func (r *TransferReader) List(ctx context.Context, userID uuid.UUID, before *uuid.UUID, limit int) ([]transfers.Transfer, error) {
	if limit < 1 || limit > transfers.MaxLimit+1 {
		return nil, transfers.ErrInvalidCommand
	}
	base := "SELECT " + transferColumns + visibleTransfers
	args := []any{userID, limit}
	if before != nil {
		anchor, err := r.Get(ctx, userID, *before)
		if err != nil {
			return nil, err
		}
		base += " AND (t.created_at,t.id) < ($3,$4)"
		args = append(args, anchor.CreatedAt, anchor.ID)
	}
	rows, err := r.db.Query(ctx, base+" ORDER BY t.created_at DESC,t.id DESC LIMIT $2", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]transfers.Transfer, 0, limit)
	for rows.Next() {
		row, err := scanTransfer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func scanTransfer(row interface{ Scan(...any) error }) (transfers.Transfer, error) {
	var t transfers.Transfer
	err := row.Scan(&t.ID, &t.Sender, &t.Receiver, &t.Amount, &t.Currency, &t.FeeAmount,
		&t.Status, &t.FailureCode, &t.Description, &t.CreatedAt, &t.CompletedAt)
	return t, err
}

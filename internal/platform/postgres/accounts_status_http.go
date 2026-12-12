package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/romangergovskiy/paycore/internal/accounts/application"
	"github.com/romangergovskiy/paycore/internal/accounts/domain"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
)

// NewAccountStatusWriter keeps the replay, status history, audit and outbox
// in the same transaction. The Accounts service still owns L3 and L5.
func NewAccountStatusWriter(db beginner) application.WriteStatus {
	return func(ctx context.Context, write application.StatusWrite, reply application.StatusReply) (idempotency.Result, error) {
		var result idempotency.Result
		err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			result, err = ExecuteIdempotent(ctx, tx, write.Idempotency, func(ctx context.Context) (idempotency.Response, error) {
				action, event := accountStatusEvent(write.Target)
				if err := checkStatusKey(ctx, tx, write, action); err != nil {
					return idempotency.Response{}, err
				}
				svc := application.Service{
					Store:  NewAccounts(tx),
					Locker: NewLedger(tx),
					OnStatusChanged: func(ctx context.Context, h domain.StatusHistory, acc domain.Account) error {
						return recordAccountStatus(ctx, tx, write, h, acc, action, event)
					},
				}
				acc, err := applyAccountStatus(ctx, svc, write)
				if err != nil && !errors.Is(err, domain.ErrAccountNotFound) &&
					!errors.Is(err, domain.ErrInvalidState) && !errors.Is(err, domain.ErrAccountNotEmpty) {
					return idempotency.Response{}, err
				}
				return reply(acc, err)
			})
			return err
		})
		return result, err
	}
}

func applyAccountStatus(ctx context.Context, svc application.Service, write application.StatusWrite) (domain.Account, error) {
	switch write.Target {
	case domain.StatusBlocked:
		return svc.Block(ctx, write.Command)
	case domain.StatusActive:
		return svc.Unblock(ctx, write.Command)
	case domain.StatusClosed:
		return svc.Close(ctx, write.Command)
	default:
		return domain.Account{}, domain.ErrInvalidAccount
	}
}

func accountStatusEvent(status domain.Status) (action, event string) {
	switch status {
	case domain.StatusBlocked:
		return "ACCOUNT_BLOCKED", "account.blocked"
	case domain.StatusActive:
		return "ACCOUNT_UNBLOCKED", "account.unblocked"
	default:
		return "ACCOUNT_CLOSED", "account.closed"
	}
}

func checkStatusKey(ctx context.Context, tx pgx.Tx, write application.StatusWrite, action string) error {
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM audit.audit_logs
		     WHERE actor_id = $1 AND action = $2 AND status_idempotency_key = $3
		)`, write.Command.ChangedBy, action, write.Idempotency.Key).Scan(&exists)
	if err != nil {
		return fmt.Errorf("account status durable key: %w", err)
	}
	if exists {
		return idempotency.ErrKeyReused
	}
	return nil
}

func recordAccountStatus(ctx context.Context, tx pgx.Tx, write application.StatusWrite, h domain.StatusHistory, acc domain.Account, action, event string) error {
	var ip any
	if write.IP.IsValid() {
		ip = write.IP
	}
	type snapshot struct {
		Status  domain.Status `json:"status"`
		Version int64         `json:"version"`
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit.audit_logs
		    (id, actor_type, actor_id, action, resource_type, resource_id,
		     before_state, after_state, ip, request_id, status_idempotency_key)
		VALUES ($1, 'STAFF', $2, $3, 'ACCOUNT', $4, $5, $6, $7, $8, $9)`,
		h.ID, h.ChangedBy, action, acc.ID, snapshot{Status: h.From, Version: acc.Version - 1},
		snapshot{Status: h.To, Version: acc.Version}, ip, nullIfEmpty(write.RequestID), write.Idempotency.Key); err != nil {
		if uniqueConstraint(err, "uq_audit_account_status_key") {
			return idempotency.ErrKeyReused
		}
		return fmt.Errorf("account status audit: %w", err)
	}

	payload, err := json.Marshal(struct {
		AccountID      string        `json:"account_id"`
		PreviousStatus domain.Status `json:"previous_status"`
		Status         domain.Status `json:"status"`
	}{AccountID: acc.ID.String(), PreviousStatus: h.From, Status: h.To})
	if err != nil {
		return err
	}
	_, err = InsertOutboxEvent(ctx, tx, outbox.Event{
		AggregateType:    "account",
		AggregateID:      acc.ID,
		AggregateVersion: acc.Version,
		Type:             event,
		Payload:          payload,
	})
	return err
}

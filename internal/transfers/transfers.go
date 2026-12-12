// Package transfers defines the customer transfer application boundary.
package transfers

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/pkg/money"
)

const (
	CreateEndpoint = "POST /api/v1/transfers"
	DefaultLimit   = 50
	MaxLimit       = 100
)

var (
	ErrNotFound       = errors.New("transfer not found")
	ErrInvalidCommand = errors.New("invalid transfer command")
)

type Command struct {
	UserID      uuid.UUID
	Sender      uuid.UUID
	Receiver    uuid.UUID
	Amount      int64
	Currency    money.Currency
	Description string
}

func (c Command) Validate() error {
	if c.UserID == uuid.Nil || c.Sender == uuid.Nil || c.Receiver == uuid.Nil || c.Sender == c.Receiver ||
		c.Amount <= 0 || c.Amount > ledger.MaxAmount || utf8.RuneCountInString(c.Description) > 255 ||
		strings.ContainsRune(c.Description, '\x00') {
		return ErrInvalidCommand
	}
	if _, err := money.FromMinor(c.Amount, c.Currency); err != nil {
		return ErrInvalidCommand
	}
	return nil
}

// Transfer is the public representation visible to its participants.
type Transfer struct {
	ID          uuid.UUID      `json:"id"`
	Sender      uuid.UUID      `json:"sender_account_id"`
	Receiver    uuid.UUID      `json:"receiver_account_id"`
	Amount      int64          `json:"amount"`
	Currency    money.Currency `json:"currency"`
	FeeAmount   int64          `json:"fee_amount"`
	Status      string         `json:"status"`
	FailureCode *string        `json:"failure_code,omitempty"`
	Description string         `json:"description,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	CompletedAt *time.Time     `json:"completed_at,omitempty"`
}

type Write func(context.Context, Command, idempotency.Request) (idempotency.Result, error)

type Reader interface {
	Get(context.Context, uuid.UUID, uuid.UUID) (Transfer, error)
	List(context.Context, uuid.UUID, *uuid.UUID, int) ([]Transfer, error)
}

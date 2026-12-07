package application

import (
	"context"
	"net/netip"

	"github.com/romangergovskiy/paycore/internal/accounts/domain"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

// StatusWrite is the transaction input for an idempotent account status change.
type StatusWrite struct {
	Command     domain.StatusCommand
	Target      domain.Status
	Idempotency idempotency.Request
	RequestID   string
	IP          netip.Addr
}

// StatusReply converts a successful change or a business rejection to a
// replayable response. A technical error must abort the whole transaction.
type StatusReply func(domain.Account, error) (idempotency.Response, error)

type WriteStatus func(context.Context, StatusWrite, StatusReply) (idempotency.Result, error)

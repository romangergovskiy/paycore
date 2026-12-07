package application

import (
	"context"

	"github.com/romangergovskiy/paycore/internal/accounts/domain"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

// WriteOpen creates an account and stores the HTTP response in the same transaction.
type WriteOpen func(context.Context, domain.OpenCommand, idempotency.Request, OpenReply) (idempotency.Result, error)

type OpenReply func(domain.Account, error) (idempotency.Response, error)

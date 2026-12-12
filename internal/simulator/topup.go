package simulator

import (
	"context"

	"github.com/google/uuid"

	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

const Endpoint = "POST /api/v1/simulator/topups"

type Topup struct {
	UserID    uuid.UUID
	AccountID uuid.UUID
	Amount    int64
	Currency  string
}

type WriteTopup func(context.Context, Topup, idempotency.Request) (idempotency.Result, error)

// Rejection contains stable replay data. The HTTP handler adds the current request ID.
type Rejection struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

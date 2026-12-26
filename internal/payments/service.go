package payments

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

const (
	RefundEndpoint   = "POST /api/v1/payments/{id}/refunds"
	CreateEndpoint   = "POST /api/v1/payments"
	GetEndpoint      = "GET /api/v1/payments/{id}"
	CaptureEndpoint  = "POST /api/v1/payments/{id}/capture"
	CancelEndpoint   = "POST /api/v1/payments/{id}/cancel"
	CheckoutEndpoint = "GET /api/v1/checkout/{id}"
	ConfirmEndpoint  = "POST /api/v1/checkout/{id}/confirm"
)

type CreateResult struct {
	Result idempotency.Result
	Token  string
}

type CreateCommand struct {
	MerchantID  uuid.UUID
	Amount      int64
	Description string
}

type ConfirmCommand struct {
	PaymentID uuid.UUID
	UserID    uuid.UUID
	AccountID uuid.UUID
	Token     string
}

type Detail struct {
	ID             uuid.UUID `json:"id"`
	Amount         int64     `json:"amount"`
	Currency       string    `json:"currency"`
	Status         string    `json:"status"`
	Description    string    `json:"description"`
	RefundedAmount int64     `json:"refunded_amount"`
	CapturedAmount int64     `json:"captured_amount"`
	FeeAmount      int64     `json:"fee_amount"`
	FailureCode    *string   `json:"failure_code,omitempty"`
	CancelReason   *string   `json:"cancel_reason,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

type Checkout struct {
	ID          uuid.UUID `json:"id"`
	Merchant    string    `json:"merchant"`
	Amount      int64     `json:"amount"`
	Currency    string    `json:"currency"`
	Description string    `json:"description"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type AuthorizeMerchant func(context.Context, string, string) (uuid.UUID, error)
type Create func(context.Context, CreateCommand, idempotency.Request) (CreateResult, error)
type Get func(context.Context, uuid.UUID, uuid.UUID) (Detail, error)
type GetCheckout func(context.Context, uuid.UUID, string) (Checkout, error)
type Confirm func(context.Context, ConfirmCommand, string) (idempotency.Result, error)
type Transition func(context.Context, uuid.UUID, uuid.UUID, string) (idempotency.Result, error)

type RefundCommand struct {
	MerchantID, PaymentID uuid.UUID
	Amount                int64
	Reason                string
	Request               idempotency.Request
}
type Refund func(context.Context, RefundCommand) (idempotency.Result, error)

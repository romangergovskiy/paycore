// Package merchants defines the merchant onboarding and test API-key boundary.
package merchants

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

const (
	CreateEndpoint = "POST /api/v1/merchants"
	ListEndpoint   = "GET /api/v1/merchants/me"
	CreateKeyPath  = "POST /api/v1/merchants/api-keys"
	RevokeKeyPath  = "POST /api/v1/merchants/api-keys/{id}/revoke"
	KeyPrefix      = "pc_test_"
)

var (
	ErrInvalidCommand = errors.New("invalid merchant command")
	ErrForbidden      = errors.New("merchant access forbidden")
	ErrNotFound       = errors.New("merchant or API key not found")
)

type Merchant struct {
	ID                  uuid.UUID `json:"id"`
	LegalName           string    `json:"legal_name"`
	DisplayName         string    `json:"display_name"`
	Status              string    `json:"status"`
	MemberRole          string    `json:"member_role"`
	SettlementAccountID uuid.UUID `json:"settlement_account_id"`
	Currency            string    `json:"currency"`
}

type CreateCommand struct {
	UserID      uuid.UUID
	LegalName   string
	DisplayName string
}

func (c CreateCommand) Validate() error {
	if c.UserID == uuid.Nil || !validName(c.LegalName, 200) || !validName(c.DisplayName, 100) {
		return ErrInvalidCommand
	}
	return nil
}

func validName(s string, max int) bool {
	s = strings.TrimSpace(s)
	return s != "" && utf8.ValidString(s) && !strings.ContainsRune(s, '\x00') && utf8.RuneCountInString(s) <= max
}

type Create func(context.Context, CreateCommand, idempotency.Request) (idempotency.Result, error)

type Reader interface {
	ListForUser(context.Context, uuid.UUID) ([]Merchant, error)
}

type IssueKeyCommand struct {
	UserID      uuid.UUID
	MerchantID  uuid.UUID
	Scopes      []string
	RequestKey  string
	RequestHash []byte
}

type APIKey struct {
	ID         uuid.UUID `json:"id"`
	MerchantID uuid.UUID `json:"merchant_id"`
	Prefix     string    `json:"prefix"`
	Secret     string    `json:"secret"`
	Mode       string    `json:"mode"`
	Scopes     []string  `json:"scopes"`
}

var allowedScopes = map[string]struct{}{
	"payments:create":  {},
	"payments:read":    {},
	"payments:capture": {},
	"payments:cancel":  {},
	"payments:refund":  {},
}

func (c IssueKeyCommand) Validate() error {
	if c.UserID == uuid.Nil || c.MerchantID == uuid.Nil || !idempotency.ValidKey(c.RequestKey) || len(c.RequestHash) != 32 ||
		len(c.Scopes) == 0 || len(c.Scopes) > len(allowedScopes) {
		return ErrInvalidCommand
	}
	seen := make(map[string]struct{}, len(c.Scopes))
	for _, scope := range c.Scopes {
		if _, ok := allowedScopes[scope]; !ok {
			return ErrInvalidCommand
		}
		if _, ok := seen[scope]; ok {
			return ErrInvalidCommand
		}
		seen[scope] = struct{}{}
	}
	return nil
}

type IssueKey func(context.Context, IssueKeyCommand) (APIKey, error)
type RevokeKey func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error

const PayoutEndpoint = "POST /api/v1/merchants/{id}/payouts"

type PayoutCommand struct {
	UserID, MerchantID uuid.UUID
	Amount             int64
	Request            idempotency.Request
}

type Payout func(context.Context, PayoutCommand) (idempotency.Result, error)

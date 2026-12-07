package accountshttp

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/romangergovskiy/paycore/internal/accounts/application"
	"github.com/romangergovskiy/paycore/internal/accounts/domain"
	authdomain "github.com/romangergovskiy/paycore/internal/auth/domain"
	"github.com/romangergovskiy/paycore/internal/platform/httpserver"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/pkg/money"
)

const openEndpoint = "POST /api/v1/accounts"

// MountOpen registers account creation for live CUSTOMER sessions.
func MountOpen(s *httpserver.Server, parser httpserver.AccessParser, sessions httpserver.SessionValidator, open application.WriteOpen) {
	if parser == nil || sessions == nil || open == nil {
		return
	}
	authn := httpserver.BearerAuth(parser, sessions)
	customer := httpserver.RequireRole(authdomain.RoleCustomer)
	s.Handle(openEndpoint, authn(customer(openHandler(open))))
}

type openBody struct {
	Currency money.Currency `json:"currency"`
	Name     string         `json:"name,omitempty"`
	Purpose  domain.Purpose `json:"purpose"`
}

func openHandler(open application.WriteOpen) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := principalOrUnauthorized(w, r)
		if !ok {
			return
		}
		key, err := requestKey(r)
		if err != nil {
			writeAccountMutationError(w, r, err)
			return
		}
		body, err := decodeAccountBody[openBody](r.Body)
		if err != nil {
			writeError(w, r, err)
			return
		}
		if err := validateOpenBody(body); err != nil {
			writeError(w, r, err)
			return
		}
		canonical, err := json.Marshal(body)
		if err != nil {
			writeError(w, r, err)
			return
		}
		cmd := domain.OpenCommand{
			UserID:    &p.UserID,
			Purpose:   body.Purpose,
			Currency:  body.Currency,
			Name:      body.Name,
			Reason:    "CUSTOMER_OPEN",
			ChangedBy: p.UserID,
		}
		result, err := open(r.Context(), cmd, idempotency.Request{
			Scope:    idempotency.UserScope(p.UserID),
			Endpoint: openEndpoint,
			Key:      key,
			Hash:     idempotency.Hash(openEndpoint, nil, canonical),
		}, func(acc domain.Account, err error) (idempotency.Response, error) {
			if err != nil {
				return accountMutationRejection(err, http.StatusUnprocessableEntity)
			}
			body, err := json.Marshal(accountDTOFrom(acc))
			return idempotency.Response{Status: http.StatusCreated, Body: body, ResourceType: "account", ResourceID: &acc.ID}, err
		})
		if err != nil {
			writeAccountMutationError(w, r, err)
			return
		}
		writeMutationResult(w, r, result)
	}
}

func validateOpenBody(body openBody) error {
	if body.Currency == "" || strings.ContainsRune(body.Name, 0) || utf8.RuneCountInString(body.Name) > 120 {
		return domain.ErrInvalidAccount
	}
	if body.Purpose != domain.PurposeMain && body.Purpose != domain.PurposeSavings {
		return domain.ErrInvalidAccount
	}
	return nil
}

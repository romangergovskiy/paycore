package merchantshttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	authdomain "github.com/romangergovskiy/paycore/internal/auth/domain"
	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/httpserver"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

type createBody struct {
	LegalName   string `json:"legal_name"`
	DisplayName string `json:"display_name"`
}

type issueKeyBody struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	Scopes     []string  `json:"scopes"`
}

type revokeKeyBody struct {
	MerchantID uuid.UUID `json:"merchant_id"`
}

func Mount(s *httpserver.Server, parser httpserver.AccessParser, sessions httpserver.SessionValidator, create merchants.Create, read merchants.Reader, issue merchants.IssueKey, revoke merchants.RevokeKey) {
	if parser == nil || sessions == nil || create == nil || read == nil || issue == nil || revoke == nil {
		return
	}
	authn := httpserver.BearerAuth(parser, sessions)
	customer := httpserver.RequireRole(authdomain.RoleCustomer)
	merchant := httpserver.RequireRole(authdomain.RoleMerchant)
	s.Handle(merchants.CreateEndpoint, authn(customer(http.HandlerFunc(createHandler(create)))))
	s.Handle(merchants.ListEndpoint, authn(merchant(http.HandlerFunc(listHandler(read)))))
	s.Handle(merchants.CreateKeyPath, authn(merchant(http.HandlerFunc(issueHandler(issue)))))
	s.Handle("POST /api/v1/merchants/api-keys/{id}/revoke", authn(merchant(http.HandlerFunc(revokeHandler(revoke)))))
}

func createHandler(create merchants.Create) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := httpserver.PrincipalFromContext(r.Context())
		if !ok {
			httpserver.WriteError(w, r, apperror.New(apperror.KindUnauthorized, "INVALID_TOKEN", "A valid bearer token is required."))
			return
		}
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) == 0 || (len(keys) == 1 && keys[0] == "") {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key is required."))
			return
		}
		if len(keys) != 1 || !idempotency.ValidKey(keys[0]) {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid Idempotency-Key."))
			return
		}
		body, canonical, err := httpserver.DecodeMutationBody[createBody](r.Body, "legal_name", "display_name")
		if err != nil {
			httpserver.WriteError(w, r, err)
			return
		}
		if strings.TrimSpace(body.LegalName) == "" || utf8.RuneCountInString(body.LegalName) > 200 || strings.TrimSpace(body.DisplayName) == "" || utf8.RuneCountInString(body.DisplayName) > 100 {
			writeError(w, r, merchants.ErrInvalidCommand)
			return
		}
		cmd := merchants.CreateCommand{UserID: p.UserID, LegalName: strings.TrimSpace(body.LegalName), DisplayName: strings.TrimSpace(body.DisplayName)}
		result, err := create(r.Context(), cmd, idempotency.Request{
			Scope: idempotency.UserScope(p.UserID), Endpoint: merchants.CreateEndpoint, Key: keys[0],
			Hash: idempotency.Hash(merchants.CreateEndpoint, nil, canonical),
		})
		if err != nil {
			writeError(w, r, err)
			return
		}
		if result.Replayed {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		writeIdempotentResponse(w, r, result)
	}
}

func listHandler(read merchants.Reader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := httpserver.PrincipalFromContext(r.Context())
		if !ok {
			httpserver.WriteError(w, r, apperror.New(apperror.KindUnauthorized, "INVALID_TOKEN", "A valid bearer token is required."))
			return
		}
		rows, err := read.ListForUser(r.Context(), p.UserID)
		if err != nil {
			writeError(w, r, err)
			return
		}
		httpserver.WriteJSON(w, http.StatusOK, struct {
			Merchants []merchants.Merchant `json:"merchants"`
		}{Merchants: rows})
	}
}

func issueHandler(issue merchants.IssueKey) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := httpserver.PrincipalFromContext(r.Context())
		if !ok {
			httpserver.WriteError(w, r, apperror.New(apperror.KindUnauthorized, "INVALID_TOKEN", "A valid bearer token is required."))
			return
		}
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) == 0 || (len(keys) == 1 && keys[0] == "") {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key is required."))
			return
		}
		if len(keys) != 1 || !idempotency.ValidKey(keys[0]) {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid Idempotency-Key."))
			return
		}
		body, canonical, err := httpserver.DecodeMutationBody[issueKeyBody](r.Body, "merchant_id", "scopes")
		if err != nil {
			httpserver.WriteError(w, r, err)
			return
		}
		key, err := issue(r.Context(), merchants.IssueKeyCommand{
			UserID: p.UserID, MerchantID: body.MerchantID, Scopes: body.Scopes, RequestKey: keys[0],
			RequestHash: idempotency.Hash(merchants.CreateKeyPath, nil, canonical),
		})
		if err != nil {
			writeError(w, r, err)
			return
		}
		httpserver.WriteJSON(w, http.StatusCreated, key)
	}
}

func revokeHandler(revoke merchants.RevokeKey) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := httpserver.PrincipalFromContext(r.Context())
		if !ok {
			httpserver.WriteError(w, r, apperror.New(apperror.KindUnauthorized, "INVALID_TOKEN", "A valid bearer token is required."))
			return
		}
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil || id == uuid.Nil {
			writeError(w, r, merchants.ErrInvalidCommand)
			return
		}
		body, _, err := httpserver.DecodeMutationBody[revokeKeyBody](r.Body, "merchant_id")
		if err != nil {
			httpserver.WriteError(w, r, err)
			return
		}
		if err := revoke(r.Context(), p.UserID, body.MerchantID, id); err != nil {
			writeError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeIdempotentResponse(w http.ResponseWriter, r *http.Request, result idempotency.Result) {
	if result.Response.Status >= http.StatusBadRequest {
		var payload struct {
			Error struct {
				Code      string `json:"code"`
				Message   string `json:"message"`
				RequestID string `json:"request_id,omitempty"`
			} `json:"error"`
		}
		if err := json.Unmarshal(result.Response.Body, &payload); err != nil {
			httpserver.WriteError(w, r, err)
			return
		}
		payload.Error.RequestID = httpserver.RequestID(r.Context())
		httpserver.WriteJSON(w, result.Response.Status, payload)
		return
	}
	var payload any
	if err := json.Unmarshal(result.Response.Body, &payload); err != nil {
		httpserver.WriteError(w, r, err)
		return
	}
	httpserver.WriteJSON(w, result.Response.Status, payload)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, merchants.ErrInvalidCommand):
		err = apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid merchant request.")
	case errors.Is(err, merchants.ErrForbidden):
		err = apperror.New(apperror.KindForbidden, "FORBIDDEN", "This merchant action is not permitted.")
	case errors.Is(err, merchants.ErrNotFound):
		err = apperror.New(apperror.KindNotFound, "NOT_FOUND", "Merchant or API key not found.")
	case errors.Is(err, idempotency.ErrKeyInvalid):
		err = apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid idempotency request.")
	case errors.Is(err, idempotency.ErrKeyReused):
		err = apperror.New(apperror.KindConflict, "IDEMPOTENCY_KEY_REUSED", "Idempotency-Key was already used for a different request.")
	case errors.Is(err, idempotency.ErrInProgress):
		err = apperror.New(apperror.KindConflict, "REQUEST_IN_PROGRESS", "Request is in progress.")
	}
	httpserver.WriteError(w, r, err)
}

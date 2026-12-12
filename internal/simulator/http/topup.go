package simulatorhttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	authdomain "github.com/romangergovskiy/paycore/internal/auth/domain"
	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/httpserver"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/simulator"
)

type topupBody struct {
	AccountID uuid.UUID `json:"account_id"`
	Amount    int64     `json:"amount"`
	Currency  string    `json:"currency"`
}

func Mount(s *httpserver.Server, parser httpserver.AccessParser, sessions httpserver.SessionValidator, write simulator.WriteTopup) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := httpserver.PrincipalFromContext(r.Context())
		if !ok {
			httpserver.WriteError(w, r, apperror.New(apperror.KindUnauthorized, "INVALID_TOKEN", "Invalid access token."))
			return
		}
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) == 0 || (len(keys) == 1 && keys[0] == "") {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key is required."))
			return
		}
		if len(keys) != 1 || !idempotency.ValidKey(keys[0]) {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, "INVALID_REQUEST", "Invalid Idempotency-Key."))
			return
		}
		body, canonical, err := httpserver.DecodeMutationBody[topupBody](r.Body, "account_id", "amount", "currency")
		if err != nil {
			httpserver.WriteError(w, r, err)
			return
		}
		if body.AccountID == uuid.Nil || body.Amount <= 0 || body.Amount > ledger.MaxAmount || body.Currency == "" {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, "INVALID_REQUEST", "Provide a valid account ID, positive amount in minor units, and currency."))
			return
		}
		result, err := write(r.Context(), simulator.Topup{
			UserID: p.UserID, AccountID: body.AccountID, Amount: body.Amount, Currency: body.Currency,
		}, idempotency.Request{
			Scope: idempotency.UserScope(p.UserID), Endpoint: simulator.Endpoint, Key: keys[0],
			Hash: idempotency.Hash(simulator.Endpoint, nil, canonical),
		})
		if err != nil {
			writeTopupError(w, r, err)
			return
		}
		response := result.Response
		var output any = response.Body
		if response.Status >= http.StatusBadRequest {
			var rejection simulator.Rejection
			if err := json.Unmarshal(response.Body, &rejection); err != nil {
				httpserver.WriteError(w, r, err)
				return
			}
			output = map[string]any{"error": struct {
				simulator.Rejection
				RequestID string `json:"request_id,omitempty"`
			}{rejection, httpserver.RequestID(r.Context())}}
		}
		if result.Replayed {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		httpserver.WriteJSON(w, response.Status, output)
	})
	s.Handle(simulator.Endpoint, httpserver.BearerAuth(parser, sessions)(httpserver.RequireRole(authdomain.RoleCustomer)(handler)))
}

func writeTopupError(w http.ResponseWriter, r *http.Request, err error) {
	var protocol *idempotency.Error
	if errors.As(err, &protocol) {
		if protocol.Code == idempotency.CodeInProgress {
			w.Header().Set("Retry-After", "1")
		}
		err = apperror.Wrap(err, apperror.KindConflict, protocol.Code, protocol.Message)
	}
	var retry interface{ RetryAfter() time.Duration }
	if errors.As(err, &retry) {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(retry.RetryAfter()/time.Second), 10))
	}
	httpserver.WriteError(w, r, err)
}

package transfershttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	authdomain "github.com/romangergovskiy/paycore/internal/auth/domain"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/httpserver"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/transfers"
	"github.com/romangergovskiy/paycore/pkg/money"
)

type createBody struct {
	Sender      uuid.UUID      `json:"sender_account_id"`
	Receiver    uuid.UUID      `json:"receiver_account_id"`
	Amount      int64          `json:"amount"`
	Currency    money.Currency `json:"currency"`
	Description string         `json:"description"`
}

type errorPayload struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id,omitempty"`
}

func Mount(s *httpserver.Server, parser httpserver.AccessParser, sessions httpserver.SessionValidator, write transfers.Write, read transfers.Reader) {
	auth := httpserver.BearerAuth(parser, sessions)
	customer := httpserver.RequireRole(authdomain.RoleCustomer)
	s.Handle(transfers.CreateEndpoint, auth(customer(create(write))))
	s.Handle("GET /api/v1/transfers/{id}", auth(customer(get(read))))
	s.Handle("GET /api/v1/transfers", auth(customer(list(read))))
}

func create(write transfers.Write) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, _ := httpserver.PrincipalFromContext(r.Context())
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) == 0 || (len(keys) == 1 && keys[0] == "") {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key is required."))
			return
		}
		if len(keys) != 1 || !idempotency.ValidKey(keys[0]) {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid Idempotency-Key."))
			return
		}
		body, canonical, err := httpserver.DecodeMutationBody[createBody](r.Body,
			"sender_account_id", "receiver_account_id", "amount", "currency", "description")
		if err != nil {
			httpserver.WriteError(w, r, err)
			return
		}
		cmd := transfers.Command{UserID: p.UserID, Sender: body.Sender, Receiver: body.Receiver,
			Amount: body.Amount, Currency: body.Currency, Description: body.Description}
		result, err := write(r.Context(), cmd, idempotency.Request{
			Scope: idempotency.UserScope(p.UserID), Endpoint: transfers.CreateEndpoint, Key: keys[0],
			Hash: idempotency.Hash(transfers.CreateEndpoint, nil, canonical),
		})
		if err != nil {
			writeError(w, r, err)
			return
		}
		var payload any = result.Response.Body
		if result.Response.Status >= http.StatusBadRequest {
			var rejection errorPayload
			if err := json.Unmarshal(result.Response.Body, &rejection); err != nil {
				httpserver.WriteError(w, r, err)
				return
			}
			rejection.RequestID = httpserver.RequestID(r.Context())
			payload = struct {
				Error errorPayload `json:"error"`
			}{rejection}
		}
		if result.Replayed {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		httpserver.WriteJSON(w, result.Response.Status, payload)
	}
}

func get(read transfers.Reader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, _ := httpserver.PrincipalFromContext(r.Context())
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil || id == uuid.Nil {
			writeError(w, r, transfers.ErrInvalidCommand)
			return
		}
		row, err := read.Get(r.Context(), p.UserID, id)
		if err != nil {
			writeError(w, r, err)
			return
		}
		httpserver.WriteJSON(w, http.StatusOK, row)
	}
}

func list(read transfers.Reader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, _ := httpserver.PrincipalFromContext(r.Context())
		q := r.URL.Query()
		limit := transfers.DefaultLimit
		if q.Has("limit") {
			var err error
			limit, err = strconv.Atoi(q.Get("limit"))
			if err != nil || limit < 1 || limit > transfers.MaxLimit {
				writeError(w, r, transfers.ErrInvalidCommand)
				return
			}
		}
		var before *uuid.UUID
		if q.Has("before") {
			id, err := uuid.Parse(q.Get("before"))
			if err != nil || id == uuid.Nil {
				writeError(w, r, transfers.ErrInvalidCommand)
				return
			}
			before = &id
		}
		rows, err := read.List(r.Context(), p.UserID, before, limit+1)
		if err != nil {
			writeError(w, r, err)
			return
		}
		page := struct {
			Transfers  []transfers.Transfer `json:"transfers"`
			NextBefore *uuid.UUID           `json:"next_before,omitempty"`
		}{Transfers: rows}
		if len(rows) > limit {
			page.Transfers = rows[:limit]
			page.NextBefore = &rows[limit-1].ID
		}
		httpserver.WriteJSON(w, http.StatusOK, page)
	}
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var protocol *idempotency.Error
	switch {
	case errors.Is(err, transfers.ErrInvalidCommand):
		err = apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid transfer request.")
	case errors.Is(err, transfers.ErrNotFound):
		err = apperror.New(apperror.KindNotFound, "TRANSFER_NOT_FOUND", "Transfer not found.")
	case errors.As(err, &protocol):
		kind := apperror.KindConflict
		if protocol.Code == idempotency.CodeKeyInvalid {
			kind = apperror.KindInvalid
		}
		if protocol.Code == idempotency.CodeInProgress {
			w.Header().Set("Retry-After", "1")
		}
		err = apperror.Wrap(err, kind, protocol.Code, protocol.Message)
	}
	var retry interface{ RetryAfter() time.Duration }
	if errors.As(err, &retry) {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(retry.RetryAfter()/time.Second), 10))
	}
	httpserver.WriteError(w, r, err)
}

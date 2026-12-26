package paymentshttp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	authdomain "github.com/romangergovskiy/paycore/internal/auth/domain"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/httpserver"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

type Endpoints struct {
	Authorize payments.AuthorizeMerchant
	Create    payments.Create
	Get       payments.Get
	Checkout  payments.GetCheckout
	Confirm   payments.Confirm
	Capture   payments.Transition
	Refund    payments.Refund
	Cancel    payments.Transition
}

func Mount(s *httpserver.Server, parser httpserver.AccessParser, sessions httpserver.SessionValidator, e Endpoints) {
	auth := httpserver.BearerAuth(parser, sessions)
	customer := httpserver.RequireRole(authdomain.RoleCustomer)
	s.Handle(payments.CreateEndpoint, e.merchant("payments:create", e.create))
	s.Handle(payments.GetEndpoint, e.merchant("payments:read", e.get))
	s.Handle(payments.CaptureEndpoint, e.merchant("payments:capture", transition(e.Capture)))
	s.Handle(payments.RefundEndpoint, e.merchant("payments:refund", e.refund))
	s.Handle(payments.CancelEndpoint, e.merchant("payments:cancel", transition(e.Cancel)))
	s.Handle(payments.CheckoutEndpoint, private(auth(customer(http.HandlerFunc(e.checkout)))))
	s.Handle(payments.ConfirmEndpoint, private(auth(customer(http.HandlerFunc(e.confirm)))))
}

func private(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	}
}

func (e Endpoints) merchant(scope string, next func(http.ResponseWriter, *http.Request, uuid.UUID)) http.HandlerFunc {
	return private(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fields := r.Header.Values("Authorization")
		if len(fields) != 1 {
			writeKeyError(w, r, apperror.New(apperror.KindUnauthorized, "INVALID_API_KEY", "Invalid merchant API key."))
			return
		}
		scheme, key, ok := strings.Cut(fields[0], " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || key == "" || strings.ContainsAny(key, " \t,") {
			writeKeyError(w, r, apperror.New(apperror.KindUnauthorized, "INVALID_API_KEY", "Invalid merchant API key."))
			return
		}
		merchant, err := e.Authorize(r.Context(), key, scope)
		if err != nil {
			writeKeyError(w, r, err)
			return
		}
		next(w, r, merchant)
	}))
}

func writeKeyError(w http.ResponseWriter, r *http.Request, err error) {
	var app *apperror.Error
	if errors.As(err, &app) && app.Kind == apperror.KindUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeError(w, r, err)
}

type createBody struct {
	Amount      int64  `json:"amount"`
	Currency    string `json:"currency"`
	Description string `json:"description"`
}

func (e Endpoints) create(w http.ResponseWriter, r *http.Request, merchant uuid.UUID) {
	key, err := requestKey(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	body, canonical, err := httpserver.DecodeMutationBody[createBody](r.Body, "amount", "currency", "description")
	if err != nil {
		writeError(w, r, err)
		return
	}
	if body.Currency != "RUB" {
		writeError(w, r, invalidRequest())
		return
	}
	cmd := payments.CreateCommand{MerchantID: merchant, Amount: body.Amount, Description: body.Description}
	result, err := e.Create(r.Context(), cmd, idempotency.Request{
		Scope: idempotency.MerchantScope(merchant), Endpoint: payments.CreateEndpoint, Key: key, Hash: idempotency.Hash(payments.CreateEndpoint, nil, canonical),
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	response := result.Result.Response
	if response.Status != http.StatusCreated {
		writeResult(w, r, result.Result)
		return
	}
	var p struct {
		ID        uuid.UUID `json:"id"`
		Status    string    `json:"status"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(response.Body, &p); err != nil {
		writeError(w, r, err)
		return
	}
	if p.ID == uuid.Nil || result.Token == "" {
		writeError(w, r, errors.New("created checkout response is incomplete"))
		return
	}
	if result.Result.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	// The frontend reads the fragment and sends the credential explicitly; the
	// fragment is never part of a navigation request or access log.
	httpserver.WriteJSON(w, http.StatusCreated, struct {
		ID          uuid.UUID `json:"id"`
		Status      string    `json:"status"`
		ExpiresAt   time.Time `json:"expires_at"`
		Amount      int64     `json:"amount"`
		Currency    string    `json:"currency"`
		CheckoutURL string    `json:"checkout_url"`
	}{p.ID, p.Status, p.ExpiresAt, body.Amount, body.Currency, "/checkout/" + p.ID.String() + "#token=" + result.Token})
}

func (e Endpoints) get(w http.ResponseWriter, r *http.Request, merchant uuid.UUID) {
	id, err := paymentID(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	p, err := e.Get(r.Context(), merchant, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, p)
}

func (e Endpoints) checkout(w http.ResponseWriter, r *http.Request) {
	id, token, err := checkoutRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data, err := e.Checkout(r.Context(), id, token)
	if err != nil {
		writeError(w, r, err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, data)
}

func (e Endpoints) confirm(w http.ResponseWriter, r *http.Request) {
	id, token, err := checkoutRequest(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	key, err := requestKey(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	body, _, err := httpserver.DecodeMutationBody[struct {
		AccountID uuid.UUID `json:"account_id"`
	}](r.Body, "account_id")
	if err != nil {
		writeError(w, r, err)
		return
	}
	if body.AccountID == uuid.Nil {
		writeError(w, r, invalidRequest())
		return
	}
	p, _ := httpserver.PrincipalFromContext(r.Context())
	result, err := e.Confirm(r.Context(), payments.ConfirmCommand{PaymentID: id, UserID: p.UserID, AccountID: body.AccountID, Token: token}, key)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeResult(w, r, result)
}

func transition(run payments.Transition) func(http.ResponseWriter, *http.Request, uuid.UUID) {
	return func(w http.ResponseWriter, r *http.Request, merchant uuid.UUID) {
		id, err := paymentID(r)
		if err != nil {
			writeError(w, r, err)
			return
		}
		key, err := requestKey(r)
		if err != nil {
			writeError(w, r, err)
			return
		}
		// These transitions have no parameters. Accept an absent body or an
		// otherwise empty JSON object; do not silently ignore unsupported fields.
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, r, err)
			return
		}
		if len(bytes.TrimSpace(raw)) != 0 {
			if _, _, err := httpserver.DecodeMutationBody[struct{}](bytes.NewReader(raw)); err != nil {
				writeError(w, r, err)
				return
			}
		}
		result, err := run(r.Context(), merchant, id, key)
		if err != nil {
			writeError(w, r, err)
			return
		}
		writeResult(w, r, result)
	}
}

func paymentID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalidRequest()
	}
	return id, nil
}

func checkoutRequest(r *http.Request) (uuid.UUID, string, error) {
	id, err := paymentID(r)
	if err != nil {
		return uuid.Nil, "", err
	}
	values := r.Header.Values("X-Checkout-Token")
	if len(values) == 1 && len(values[0]) == 43 {
		if _, err := base64.RawURLEncoding.Strict().DecodeString(values[0]); err == nil {
			return id, values[0], nil
		}
	}
	return uuid.Nil, "", apperror.New(apperror.KindNotFound, "CHECKOUT_NOT_FOUND", "Checkout not found.")
}

func requestKey(r *http.Request) (string, error) {
	values := r.Header.Values("Idempotency-Key")
	if len(values) == 0 || (len(values) == 1 && values[0] == "") {
		return "", apperror.New(apperror.KindInvalid, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key is required.")
	}
	if len(values) != 1 || !idempotency.ValidKey(values[0]) {
		return "", invalidRequest()
	}
	return values[0], nil
}

func invalidRequest() *apperror.Error {
	return apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Invalid payment request.")
}

func writeResult(w http.ResponseWriter, r *http.Request, result idempotency.Result) {
	if result.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	if result.Response.Status >= http.StatusBadRequest {
		var payload struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(result.Response.Body, &payload); err != nil {
			writeError(w, r, err)
			return
		}
		if result.Response.Status != http.StatusUnprocessableEntity || payload.Error.Code == "" {
			writeError(w, r, errors.New("invalid cached payment rejection"))
			return
		}
		writeError(w, r, apperror.New(apperror.KindUnprocessable, payload.Error.Code, payload.Error.Message))
		return
	}
	httpserver.WriteJSON(w, result.Response.Status, json.RawMessage(result.Response.Body))
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var protocol *idempotency.Error
	if errors.As(err, &protocol) {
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

func (e Endpoints) refund(w http.ResponseWriter, r *http.Request, merchant uuid.UUID) {
	id, err := paymentID(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	key, err := requestKey(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	body, canonical, err := httpserver.DecodeMutationBody[struct {
		Amount int64  `json:"amount"`
		Reason string `json:"reason"`
	}](r.Body, "amount", "reason")
	if err != nil {
		writeError(w, r, err)
		return
	}
	if body.Amount < 1 || body.Amount > 100000000000000 || len([]rune(body.Reason)) > 255 {
		writeError(w, r, invalidRequest())
		return
	}
	result, err := e.Refund(r.Context(), payments.RefundCommand{MerchantID: merchant, PaymentID: id, Amount: body.Amount, Reason: body.Reason,
		Request: idempotency.Request{Scope: idempotency.MerchantScope(merchant), Endpoint: payments.RefundEndpoint, Key: key, Hash: idempotency.Hash(payments.RefundEndpoint, []string{id.String()}, canonical)}})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeResult(w, r, result)
}

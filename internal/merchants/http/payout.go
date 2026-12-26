package merchantshttp

import (
	"net/http"

	"github.com/google/uuid"
	authdomain "github.com/romangergovskiy/paycore/internal/auth/domain"
	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/httpserver"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

func MountPayout(s *httpserver.Server, parser httpserver.AccessParser, sessions httpserver.SessionValidator, payout merchants.Payout) {
	if parser == nil || sessions == nil || payout == nil {
		return
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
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
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) != 1 || !idempotency.ValidKey(keys[0]) {
			httpserver.WriteError(w, r, apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "A valid Idempotency-Key is required."))
			return
		}
		body, canonical, err := httpserver.DecodeMutationBody[struct {
			Amount   int64  `json:"amount"`
			Currency string `json:"currency"`
		}](r.Body, "amount", "currency")
		if err != nil {
			writeError(w, r, err)
			return
		}
		if body.Amount < 1 || body.Amount > 100000000000000 || body.Currency != "RUB" {
			writeError(w, r, merchants.ErrInvalidCommand)
			return
		}
		result, err := payout(r.Context(), merchants.PayoutCommand{UserID: p.UserID, MerchantID: id, Amount: body.Amount, Request: idempotency.Request{Scope: idempotency.MerchantScope(id), Endpoint: merchants.PayoutEndpoint, Key: keys[0], Hash: idempotency.Hash(merchants.PayoutEndpoint, []string{id.String()}, canonical)}})
		if err != nil {
			writeError(w, r, err)
			return
		}
		if result.Replayed {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		writeIdempotentResponse(w, r, result)
	})
	s.Handle(merchants.PayoutEndpoint, httpserver.BearerAuth(parser, sessions)(httpserver.RequireRole(authdomain.RoleMerchant)(handler)))
}

package accountshttp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/romangergovskiy/paycore/internal/accounts/application"
	"github.com/romangergovskiy/paycore/internal/accounts/domain"
	authdomain "github.com/romangergovskiy/paycore/internal/auth/domain"
	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/httpserver"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

// MountAdminStatus registers account status writes for live ADMIN sessions.
func MountAdminStatus(s *httpserver.Server, parser httpserver.AccessParser, sessions httpserver.SessionValidator, write application.WriteStatus) {
	if parser == nil || sessions == nil || write == nil {
		return
	}
	authn := httpserver.BearerAuth(parser, sessions)
	admin := httpserver.RequireRole(authdomain.RoleAdmin)
	s.Handle("POST /api/v1/admin/accounts/{id}/block", authn(admin(statusHandler(write, domain.StatusBlocked))))
	s.Handle("POST /api/v1/admin/accounts/{id}/unblock", authn(admin(statusHandler(write, domain.StatusActive))))
	s.Handle("POST /api/v1/admin/accounts/{id}/close", authn(admin(statusHandler(write, domain.StatusClosed))))
}

type statusBody struct {
	Reason string `json:"reason"`
}

func statusHandler(write application.WriteStatus, target domain.Status) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := principalOrUnauthorized(w, r)
		if !ok {
			return
		}
		id, err := parsePathUUID(r)
		if err != nil {
			writeError(w, r, err)
			return
		}
		key, err := requestKey(r)
		if err != nil {
			writeAccountMutationError(w, r, err)
			return
		}

		body, canonical, err := decodeAccountBody[statusBody](r.Body, "reason")
		if err != nil {
			writeError(w, r, err)
			return
		}
		if strings.TrimSpace(body.Reason) == "" || strings.ContainsRune(body.Reason, 0) || utf8.RuneCountInString(body.Reason) > 500 {
			writeError(w, r, authdomain.ErrInvalidRequest)
			return
		}
		cmd := domain.StatusCommand{ID: id, Reason: body.Reason, ChangedBy: p.UserID}
		if err := domain.ValidateStatusCommand(cmd); err != nil {
			writeError(w, r, err)
			return
		}
		requestID := httpserver.RequestID(r.Context())
		remote, _ := netip.ParseAddrPort(r.RemoteAddr)
		result, err := write(r.Context(), application.StatusWrite{
			Command: cmd,
			Target:  target,
			Idempotency: idempotency.Request{
				Scope:    idempotency.UserScope(p.UserID),
				Endpoint: r.Pattern,
				Key:      key,
				Hash:     idempotency.Hash(r.Pattern, []string{id.String()}, canonical),
			},
			RequestID: requestID,
			IP:        remote.Addr().Unmap().WithZone(""),
		}, func(acc domain.Account, err error) (idempotency.Response, error) {
			return accountStatusReply(acc, err)
		})
		if err != nil {
			writeAccountMutationError(w, r, err)
			return
		}
		writeMutationResult(w, r, result)
	}
}

func decodeAccountBody[T any](r io.Reader, fields ...string) (T, []byte, error) {
	var body T
	decoder := json.NewDecoder(r)
	object, err := decodeAccountObject(decoder, fields)
	if err != nil {
		return body, nil, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return body, nil, accountBodyError(err)
	}
	if err := json.Unmarshal(object, &body); err != nil {
		return body, nil, authdomain.ErrInvalidRequest
	}
	canonical, err := idempotency.CanonicalJSON(object)
	if err != nil {
		return body, nil, authdomain.ErrInvalidRequest
	}
	return body, canonical, nil
}

func decodeAccountObject(decoder *json.Decoder, fields []string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return nil, accountBodyError(err)
	}

	object := json.NewDecoder(bytes.NewReader(raw))
	token, err := object.Token()
	if err != nil || token != json.Delim('{') {
		return nil, authdomain.ErrInvalidRequest
	}
	// The typed decoder accepts aliases and uses the last occurrence. Reject
	// both so the canonical hash and the executed request agree.
	seen := make(map[string]bool, len(fields))
	for object.More() {
		token, err := object.Token()
		key, ok := token.(string)
		if err != nil || !ok || !slices.Contains(fields, key) || seen[key] {
			return nil, authdomain.ErrInvalidRequest
		}
		seen[key] = true
		var value json.RawMessage
		if err := object.Decode(&value); err != nil {
			return nil, authdomain.ErrInvalidRequest
		}
	}
	return raw, nil
}

func accountBodyError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return err
	}
	return authdomain.ErrInvalidRequest
}

func accountStatusReply(acc domain.Account, err error) (idempotency.Response, error) {
	if err == nil {
		body, err := json.Marshal(accountDTOFrom(acc))
		return idempotency.Response{Status: http.StatusOK, Body: body, ResourceType: "account", ResourceID: &acc.ID}, err
	}
	status := http.StatusConflict
	if errors.Is(err, domain.ErrAccountNotFound) {
		status = http.StatusNotFound
	}
	return accountMutationRejection(err, status)
}

type mutationError struct {
	Error struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id,omitempty"`
	} `json:"error"`
}

func accountMutationRejection(err error, status int) (idempotency.Response, error) {
	e := apperror.From(mapError(err))
	var payload mutationError
	payload.Error.Code = e.Code
	payload.Error.Message = e.PublicMessage()
	body, err := json.Marshal(payload)
	return idempotency.Response{Status: status, Body: body}, err
}

func requestKey(r *http.Request) (string, error) {
	values := r.Header.Values("Idempotency-Key")
	if len(values) == 0 || (len(values) == 1 && values[0] == "") {
		return "", apperror.New(apperror.KindInvalid, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key is required.")
	}
	if len(values) != 1 || !idempotency.ValidKey(values[0]) {
		return "", idempotency.ErrKeyInvalid
	}
	return values[0], nil
}

func writeMutationResult(w http.ResponseWriter, r *http.Request, result idempotency.Result) {
	response := result.Response
	var output any = response.Body
	if response.Status >= http.StatusBadRequest {
		var rejected mutationError
		if err := json.Unmarshal(response.Body, &rejected); err != nil {
			writeError(w, r, err)
			return
		}
		rejected.Error.RequestID = httpserver.RequestID(r.Context())
		output = rejected
	}
	if result.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	httpserver.WriteJSON(w, response.Status, output)
}

func writeAccountMutationError(w http.ResponseWriter, r *http.Request, err error) {
	var protocol *idempotency.Error
	if errors.As(err, &protocol) {
		kind := apperror.KindConflict
		switch protocol.Code {
		case idempotency.CodeKeyInvalid:
			kind = apperror.KindInvalid
		case idempotency.CodeInProgress:
			w.Header().Set("Retry-After", "1")
		}
		err = apperror.Wrap(err, kind, protocol.Code, protocol.Message)
	}
	var retry interface{ RetryAfter() time.Duration }
	if errors.As(err, &retry) {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(retry.RetryAfter()/time.Second), 10))
	}
	writeError(w, r, err)
}

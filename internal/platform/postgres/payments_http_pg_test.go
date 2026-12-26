package postgres

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/config"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

func TestPaymentsHTTPPostgres(t *testing.T) {
	ctx, c := startMigrated(t)
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	pool, err := Open(ctx, config.Postgres{DSN: c.app, MaxConns: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tokens, err := payments.NewCheckoutTokens(1, map[int][32]byte{1: {1}})
	if err != nil {
		t.Fatal(err)
	}
	const sessionTTL = 45 * time.Minute
	const holdTTL = 48 * time.Hour
	env := newAccountsHTTPEnv(t, ctx, pool, checkoutHTTPConfig{tokens: tokens, sessionTTL: sessionTTL, holdTTL: holdTTL})
	login := func(name string) httpCreds {
		t.Helper()
		email := pgEmail(t, name)
		if r := env.do(http.MethodPost, "/api/v1/auth/register", registerBody(email, httpPGPassword), "", nextTestIP()); r.Code != http.StatusCreated {
			t.Fatalf("register: %d", r.Code)
		}
		r := env.do(http.MethodPost, "/api/v1/auth/login", loginBody(email, httpPGPassword), "", nextTestIP())
		if r.Code != http.StatusOK {
			t.Fatalf("login: %d", r.Code)
		}
		return decodeCreds(t, r.Body)
	}
	buyer := login("pay-buyer")
	other := login("pay-other")
	shopOwner := insertUser(t, ctx, owner)
	otherOwner := insertUser(t, ctx, owner)
	makeShop := func(user uuid.UUID, name string) uuid.UUID {
		t.Helper()
		r, err := NewMerchantWriter(app)(ctx, merchants.CreateCommand{UserID: user, LegalName: name + " LLC", DisplayName: name},
			demoRequest(t, idempotency.UserScope(user), merchants.CreateEndpoint, name, "{}"))
		if err != nil || r.Response.ResourceID == nil {
			t.Fatalf("merchant onboarding: %v", err)
		}
		return *r.Response.ResourceID
	}
	shop := makeShop(shopOwner, "Shop")
	otherShop := makeShop(otherOwner, "Other")
	issue := func(user, merchant uuid.UUID, label string, scopes ...string) merchants.APIKey {
		t.Helper()
		hash := sha256.Sum256([]byte(label))
		k, err := NewMerchantKeyIssuer(app)(ctx, merchants.IssueKeyCommand{UserID: user, MerchantID: merchant, RequestKey: label, RequestHash: hash[:], Scopes: scopes})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	key := issue(shopOwner, shop, "full", "payments:create", "payments:read", "payments:capture", "payments:cancel")
	readOnly := issue(shopOwner, shop, "read", "payments:read")
	foreignKey := issue(otherOwner, otherShop, "foreign", "payments:read", "payments:capture", "payments:cancel", "payments:refund")
	account := mustOpen(t, ctx, NewAccountUoW(app), buyer.User.ID, "PC-HTTP-CHECKOUT")
	topupOpened(t, ctx, app, account, 20000)
	request := func(method, path, bearer, idem, checkout, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		if checkout != "" {
			req.Header.Set("X-Checkout-Token", checkout)
		}
		r := httptest.NewRecorder()
		env.h.ServeHTTP(r, req)
		return r
	}
	check := func(r *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if r.Code != status || (code != "" && !strings.Contains(r.Body.String(), `"code":"`+code+`"`)) {
			t.Fatalf("unexpected status=%d, want=%d %s; body=%s", r.Code, status, code, r.Body)
		}
		if r.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("payment response is cacheable")
		}
		if status >= 400 && !strings.Contains(r.Body.String(), `"request_id"`) {
			t.Fatal("payment error lacks request ID")
		}
	}
	const createPath = "/api/v1/payments"
	const body = `{"amount":10000,"currency":"RUB","description":"Example"}`
	check(request("POST", createPath, buyer.AccessToken, "bad-key", "", body), 401, "INVALID_API_KEY")
	forged := key.Secret[:len(key.Prefix)+1] + strings.Repeat("A", 43)
	check(request("POST", createPath, forged, "wrong-secret", "", body), 401, "INVALID_API_KEY")
	check(request("POST", createPath, readOnly.Secret, "bad-scope", "", body), 403, "FORBIDDEN")
	check(request("POST", createPath, key.Secret, "", "", body), 400, "IDEMPOTENCY_KEY_REQUIRED")
	check(request("POST", createPath, key.Secret, "unknown-field", "", `{"amount":10000,"currency":"RUB","account_id":"ignored"}`), 400, "INVALID_REQUEST")
	check(request("POST", createPath, key.Secret, "duplicate-field", "", `{"amount":10000,"amount":10,"currency":"RUB"}`), 400, "INVALID_REQUEST")
	created := request("POST", createPath, key.Secret, "create", "", body)
	check(created, 201, "")
	replay := request("POST", createPath, key.Secret, "create", "", `{"currency":"RUB","description":"Example","amount":10000}`)
	check(replay, 201, "")
	if replay.Header().Get("Idempotent-Replayed") != "true" || replay.Body.String() != created.Body.String() {
		t.Fatal("create replay must reconstruct the same checkout URL")
	}
	check(request("POST", createPath, key.Secret, "create", "", `{"amount":20000,"currency":"RUB"}`), 409, "IDEMPOTENCY_KEY_REUSED")
	var data struct {
		ID          uuid.UUID `json:"id"`
		CheckoutURL string    `json:"checkout_url"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &data); err != nil || data.ID == uuid.Nil {
		t.Fatal("payment id unavailable")
	}
	var ttlSeconds int64
	if err := app.QueryRow(ctx, `
		SELECT extract(epoch FROM expires_at - created_at)::bigint FROM payments.checkout_sessions WHERE payment_id = $1`,
		data.ID).Scan(&ttlSeconds); err != nil || ttlSeconds != int64(sessionTTL/time.Second) {
		t.Fatalf("checkout TTL = %ds, err=%v", ttlSeconds, err)
	}
	checkoutURL, err := url.Parse(data.CheckoutURL)
	if err != nil || checkoutURL.IsAbs() || checkoutURL.RawQuery != "" || checkoutURL.Path != "/checkout/"+data.ID.String() || !strings.HasPrefix(checkoutURL.Fragment, "token=") {
		t.Fatal("checkout credential must be delivered in the URL fragment")
	}
	token := strings.TrimPrefix(checkoutURL.Fragment, "token=")
	paymentPath := createPath + "/" + data.ID.String()
	checkoutPath := "/api/v1/checkout/" + data.ID.String()
	check(request("GET", checkoutPath, "", "", token, ""), 401, "INVALID_TOKEN")
	check(request("GET", checkoutPath, buyer.AccessToken, "", strings.Repeat("A", 43), ""), 404, "CHECKOUT_NOT_FOUND")
	check(request("GET", checkoutPath, buyer.AccessToken, "", token, ""), 200, "")
	check(request("GET", paymentPath, foreignKey.Secret, "", "", ""), 404, "PAYMENT_NOT_FOUND")
	read := request("GET", paymentPath, readOnly.Secret, "", "", "")
	check(read, 200, "")
	if strings.Contains(read.Body.String(), token) || strings.Contains(read.Body.String(), account.Account.ID.String()) {
		t.Fatal("merchant read exposed checkout token or customer account")
	}
	expiringKey := issue(shopOwner, shop, "expiring", "payments:read")
	if _, err := owner.Exec(ctx, `UPDATE merchants.api_keys SET expires_at = statement_timestamp() + interval '1 hour' WHERE id = $1`, expiringKey.ID); err != nil {
		t.Fatal(err)
	}
	check(request("GET", paymentPath, expiringKey.Secret, "", "", ""), 200, "")
	if _, err := owner.Exec(ctx, `UPDATE merchants.api_keys SET expires_at = created_at + interval '1 microsecond' WHERE id = $1`, expiringKey.ID); err != nil {
		t.Fatal(err)
	}
	check(request("GET", paymentPath, expiringKey.Secret, "", "", ""), 401, "INVALID_API_KEY")
	check(request("POST", checkoutPath+"/confirm", other.AccessToken, "wrong-owner", token, fmt.Sprintf(`{"account_id":%q}`, account.Account.ID)), 404, "ACCOUNT_NOT_FOUND")
	confirmBody := fmt.Sprintf(`{"account_id":%q}`, account.Account.ID)
	check(request("POST", checkoutPath+"/confirm", buyer.AccessToken, "confirm", token, confirmBody), 200, "")
	if err := app.QueryRow(ctx, `
		SELECT extract(epoch FROM h.expires_at - p.authorized_at)::bigint
		FROM payments.payments p JOIN ledger.holds h ON h.id = p.hold_id WHERE p.id = $1`,
		data.ID).Scan(&ttlSeconds); err != nil || ttlSeconds != int64(holdTTL/time.Second) {
		t.Fatalf("hold TTL = %ds, err=%v", ttlSeconds, err)
	}
	assertLedgerInvariants(t, ctx, app)
	confirmReplay := request("POST", checkoutPath+"/confirm", buyer.AccessToken, "confirm", token, confirmBody)
	check(confirmReplay, 200, "")
	if confirmReplay.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal("confirm did not replay")
	}
	check(request("GET", checkoutPath, buyer.AccessToken, "", token, ""), 409, "INVALID_STATE")
	check(request("POST", paymentPath+"/capture", readOnly.Secret, "cap", "", ""), 403, "FORBIDDEN")
	check(request("POST", paymentPath+"/capture", foreignKey.Secret, "cap", "", ""), 404, "PAYMENT_NOT_FOUND")
	check(request("POST", paymentPath+"/capture", key.Secret, "cap", "", `{"amount":1}`), 400, "INVALID_REQUEST")
	check(request("POST", paymentPath+"/capture", key.Secret, "cap", "", ""), 200, "")
	assertLedgerInvariants(t, ctx, app)
	check(request("POST", paymentPath+"/cancel", key.Secret, "cancel-after-capture", "", ""), 409, "INVALID_STATE")
	refundKey := issue(shopOwner, shop, "refund-key", "payments:refund")
	refundPath := paymentPath + "/refunds"
	check(request("POST", refundPath, foreignKey.Secret, "foreign-refund", "", `{"amount":1}`), 404, "PAYMENT_NOT_FOUND")
	check(request("POST", refundPath, refundKey.Secret, "refund-zero", "", `{"amount":0}`), 400, "INVALID_REQUEST")
	check(request("POST", refundPath, refundKey.Secret, "refund-extra", "", `{"amount":1,"extra":true}`), 400, "INVALID_REQUEST")
	check(request("POST", refundPath, key.Secret, "refund-denied", "", `{"amount":1}`), 403, "FORBIDDEN")
	check(request("POST", refundPath, refundKey.Secret, "refund-part", "", `{"amount":1}`), 201, "")
	refundReplay := request("POST", refundPath, refundKey.Secret, "refund-part", "", `{ "amount": 1 }`)
	check(refundReplay, 201, "")
	if refundReplay.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal("refund did not replay")
	}
	check(request("POST", refundPath, refundKey.Secret, "refund-part", "", `{"amount":2}`), 409, "IDEMPOTENCY_KEY_REUSED")
	check(request("POST", refundPath, refundKey.Secret, "refund-excess", "", `{"amount":100000000000000}`), 422, "REFUND_EXCEEDS_CAPTURED")
	assertLedgerInvariants(t, ctx, app)

	unfunded := request("POST", createPath, key.Secret, "unfunded", "", `{"amount":20000,"currency":"RUB"}`)
	check(unfunded, 201, "")
	if err := json.Unmarshal(unfunded.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(data.CheckoutURL)
	if err != nil {
		t.Fatal(err)
	}
	check(request("POST", "/api/v1/checkout/"+data.ID.String()+"/confirm", buyer.AccessToken, "unfunded", strings.TrimPrefix(u.Fragment, "token="), confirmBody), 422, "INSUFFICIENT_FUNDS")
	assertLedgerInvariants(t, ctx, app)

	unpaid := request("POST", createPath, key.Secret, "unpaid", "", body)
	check(unpaid, 201, "")
	if err := json.Unmarshal(unpaid.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	check(request("POST", createPath+"/"+data.ID.String()+"/cancel", key.Secret, "cancel", "", `{}`), 200, "")
	assertLedgerInvariants(t, ctx, app)
	if err := NewMerchantKeyRevoker(app)(ctx, shopOwner, shop, key.ID); err != nil {
		t.Fatal(err)
	}
	check(request("GET", paymentPath, key.Secret, "", "", ""), 401, "INVALID_API_KEY")
	if logs := env.logs.String(); strings.Contains(logs, token) || strings.Contains(logs, key.Secret) {
		t.Fatal("payments credentials leaked into logs")
	}
}

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/romangergovskiy/paycore/internal/platform/config"
)

func TestMerchantsHTTPPostgres(t *testing.T) {
	ctx, c := startMigratedWith(t, func(ctx context.Context, dsn string) error {
		return UpTo(ctx, dsn, 13)
	})
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	pool, err := Open(ctx, config.Postgres{DSN: c.app, MaxConns: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	env := newAccountsHTTPEnv(t, ctx, pool)
	if _, err := app.Exec(ctx, `INSERT INTO merchants.merchants (id) VALUES ($1)`, uuid.Must(uuid.NewV7())); err == nil {
		t.Fatal("application role inserted an incomplete merchant outside onboarding")
	}
	if _, err := app.Exec(ctx, `INSERT INTO merchants.merchants (id, legal_name, display_name) VALUES ($1, 'Acme LLC', 'Acme')`, uuid.Must(uuid.NewV7())); err == nil {
		t.Fatal("application role inserted a merchant without its onboarding identity")
	}
	email := pgEmail(t, "merchant-owner")
	if rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody(email, httpPGPassword), "", nextTestIP()); rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	login := env.do(http.MethodPost, "/api/v1/auth/login", loginBody(email, httpPGPassword), "", nextTestIP())
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}
	cred := decodeCreds(t, login.Body)
	auth := "Bearer " + cred.AccessToken
	request := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", auth)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		env.h.ServeHTTP(rec, req)
		return rec
	}

	if rec := request(http.MethodPost, "/api/v1/merchants", "", `{"legal_name":"Acme LLC","display_name":"Acme"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing idempotency key = %d %s", rec.Code, rec.Body)
	}
	if rec := request(http.MethodGet, "/api/v1/merchants/me", "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("merchant list before onboarding = %d %s", rec.Code, rec.Body)
	}
	const createBody = `{"legal_name":"Acme LLC","display_name":"Acme"}`
	if _, err := owner.Exec(ctx, "REVOKE INSERT ON platform.outbox_events FROM paycore_app"); err != nil {
		t.Fatal(err)
	}
	if failed := request(http.MethodPost, "/api/v1/merchants", "merchant-rollback", createBody); failed.Code != http.StatusInternalServerError {
		t.Fatalf("outbox failure = %d %s", failed.Code, failed.Body)
	}
	if _, err := owner.Exec(ctx, "GRANT INSERT ON platform.outbox_events TO paycore_app"); err != nil {
		t.Fatal(err)
	}
	var partial int
	if err := app.QueryRow(ctx, `SELECT count(*) FROM merchants.merchants WHERE created_by = $1`, cred.User.ID).Scan(&partial); err != nil || partial != 0 {
		t.Fatalf("failed onboarding left merchant state: count=%d err=%v", partial, err)
	}
	if err := app.QueryRow(ctx, `SELECT count(*) FROM auth.user_roles WHERE user_id = $1 AND role_code = 'MERCHANT'`, cred.User.ID).Scan(&partial); err != nil || partial != 0 {
		t.Fatalf("failed onboarding left MERCHANT role: count=%d err=%v", partial, err)
	}
	created := request(http.MethodPost, "/api/v1/merchants", "merchant-rollback", createBody)
	if created.Code != http.StatusCreated {
		t.Fatalf("create merchant = %d %s", created.Code, created.Body)
	}
	var merchant struct {
		ID                  uuid.UUID `json:"id"`
		LegalName           string    `json:"legal_name"`
		DisplayName         string    `json:"display_name"`
		Status              string    `json:"status"`
		MemberRole          string    `json:"member_role"`
		SettlementAccountID uuid.UUID `json:"settlement_account_id"`
		Currency            string    `json:"currency"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &merchant); err != nil || merchant.ID == uuid.Nil || merchant.SettlementAccountID == uuid.Nil {
		t.Fatalf("decode merchant = %+v, %v; body=%s", merchant, err, created.Body)
	}
	if merchant.Status != "ACTIVE" || merchant.MemberRole != "OWNER" || merchant.Currency != "RUB" {
		t.Fatalf("merchant onboarding response = %+v", merchant)
	}
	replay := request(http.MethodPost, "/api/v1/merchants", "merchant-rollback", createBody)
	if replay.Code != http.StatusCreated || replay.Header().Get("Idempotent-Replayed") != "true" || replay.Body.String() != created.Body.String() {
		t.Fatalf("merchant replay = %d %s", replay.Code, replay.Body)
	}
	if reused := request(http.MethodPost, "/api/v1/merchants", "merchant-rollback", `{"legal_name":"Other LLC","display_name":"Other"}`); reused.Code != http.StatusConflict {
		t.Fatalf("reused merchant key = %d %s", reused.Code, reused.Body)
	}
	if _, err := app.Exec(ctx, `DELETE FROM platform.idempotency_keys WHERE scope = 'user:' || $1::text AND endpoint = $2 AND key = 'merchant-rollback'`, cred.User.ID, "POST /api/v1/merchants"); err != nil {
		t.Fatal(err)
	}
	if expired := request(http.MethodPost, "/api/v1/merchants", "merchant-rollback", createBody); expired.Code != http.StatusConflict {
		t.Fatalf("reused merchant key after replay expiry = %d %s", expired.Code, expired.Body)
	}

	list := request(http.MethodGet, "/api/v1/merchants/me", "", "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), merchant.ID.String()) {
		t.Fatalf("merchant list = %d %s", list.Code, list.Body)
	}
	var accountOwner, purpose, currency string
	if err := app.QueryRow(ctx, `SELECT merchant_id, account_purpose, rtrim(currency::text)
		FROM accounts.accounts WHERE id = $1`, merchant.SettlementAccountID).Scan(&accountOwner, &purpose, &currency); err != nil {
		t.Fatal(err)
	}
	if accountOwner != merchant.ID.String() || purpose != "MERCHANT_SETTLEMENT" || currency != "RUB" {
		t.Fatalf("settlement account = merchant %s, purpose %s, currency %s", accountOwner, purpose, currency)
	}
	var roles, members, accounts, journals int
	if err := app.QueryRow(ctx, `SELECT count(*) FROM auth.user_roles WHERE user_id = $1 AND role_code = 'MERCHANT'`, cred.User.ID).Scan(&roles); err != nil {
		t.Fatal(err)
	}
	if err := app.QueryRow(ctx, `SELECT count(*) FROM merchants.merchant_members WHERE merchant_id = $1 AND user_id = $2 AND member_role = 'OWNER'`, merchant.ID, cred.User.ID).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if err := app.QueryRow(ctx, `SELECT count(*) FROM accounts.accounts WHERE merchant_id = $1`, merchant.ID).Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if err := app.QueryRow(ctx, `SELECT count(*) FROM ledger.journal_transactions WHERE reference_id = $1`, merchant.SettlementAccountID).Scan(&journals); err != nil {
		t.Fatal(err)
	}
	if roles != 1 || members != 1 || accounts != 1 || journals != 0 {
		t.Fatalf("onboarding side effects roles=%d members=%d accounts=%d journals=%d", roles, members, accounts, journals)
	}
	var merchantEvents, accountEvents int
	if err := app.QueryRow(ctx, `SELECT count(*) FROM platform.outbox_events WHERE aggregate_type = 'merchant' AND aggregate_id = $1 AND event_type = 'merchant.created'`, merchant.ID).Scan(&merchantEvents); err != nil {
		t.Fatal(err)
	}
	if err := app.QueryRow(ctx, `SELECT count(*) FROM platform.outbox_events WHERE aggregate_type = 'account' AND aggregate_id = $1 AND event_type = 'account.opened'`, merchant.SettlementAccountID).Scan(&accountEvents); err != nil {
		t.Fatal(err)
	}
	if merchantEvents != 1 || accountEvents != 1 {
		t.Fatalf("outbox events merchant=%d account=%d", merchantEvents, accountEvents)
	}
	assertLedgerInvariants(t, ctx, app)

	badScope := request(http.MethodPost, "/api/v1/merchants/api-keys", "bad-scope", fmt.Sprintf(`{"merchant_id":%q,"scopes":["payments:unknown"]}`, merchant.ID))
	if badScope.Code != http.StatusBadRequest {
		t.Fatalf("unsupported API scope = %d %s", badScope.Code, badScope.Body)
	}
	missingIssueKey := request(http.MethodPost, "/api/v1/merchants/api-keys", "", fmt.Sprintf(`{"merchant_id":%q,"scopes":["payments:create"]}`, merchant.ID))
	if missingIssueKey.Code != http.StatusBadRequest {
		t.Fatalf("missing API key issuance idempotency key = %d %s", missingIssueKey.Code, missingIssueKey.Body)
	}
	issueBody := fmt.Sprintf(`{"merchant_id":%q,"scopes":["payments:create","payments:read"]}`, merchant.ID)
	issued := request(http.MethodPost, "/api/v1/merchants/api-keys", "key-issue-1", issueBody)
	if issued.Code != http.StatusCreated {
		t.Fatalf("issue key = %d %s; logs=%s", issued.Code, issued.Body, env.logs.String())
	}
	var key struct {
		ID         uuid.UUID `json:"id"`
		MerchantID uuid.UUID `json:"merchant_id"`
		Prefix     string    `json:"prefix"`
		Secret     string    `json:"secret"`
		Mode       string    `json:"mode"`
		Scopes     []string  `json:"scopes"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &key); err != nil || key.ID == uuid.Nil || key.Secret == "" {
		t.Fatalf("decode key = %+v, %v; body=%s", key, err, issued.Body)
	}
	if key.MerchantID != merchant.ID || !strings.HasPrefix(key.Secret, key.Prefix+"_") || key.Mode != "TEST" {
		t.Fatalf("issued key metadata = %+v", key)
	}
	digest := sha256.Sum256([]byte(key.Secret))
	var storedPrefix string
	var storedHash []byte
	if err := app.QueryRow(ctx, `SELECT key_prefix, key_hash FROM merchants.api_keys WHERE id = $1`, key.ID).Scan(&storedPrefix, &storedHash); err != nil {
		t.Fatal(err)
	}
	if storedPrefix != key.Prefix || string(storedHash) != string(digest[:]) || strings.Contains(env.logs.String(), key.Secret) {
		t.Fatal("API key was not stored only as its digest and prefix, or leaked into logs")
	}
	if replay := request(http.MethodPost, "/api/v1/merchants/api-keys", "key-issue-1", issueBody); replay.Code != http.StatusConflict {
		t.Fatalf("API key issuance replay = %d %s", replay.Code, replay.Body)
	}
	if revoke := request(http.MethodPost, "/api/v1/merchants/api-keys/"+key.ID.String()+"/revoke", "", fmt.Sprintf(`{"merchant_id":%q}`, merchant.ID)); revoke.Code != http.StatusNoContent {
		t.Fatalf("revoke key = %d %s", revoke.Code, revoke.Body)
	}
	var revoked bool
	if err := app.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM merchants.api_keys WHERE id = $1`, key.ID).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("key revoked = %v, %v", revoked, err)
	}
	mustFail(t, ctx, owner, `UPDATE merchants.api_keys SET key_hash = decode(repeat('00', 32), 'hex') WHERE id = $1`, key.ID)
	mustFail(t, ctx, app, `DELETE FROM merchants.api_keys WHERE id = $1`, key.ID)

	registerLogin := func(label string) (uuid.UUID, string) {
		t.Helper()
		otherEmail := pgEmail(t, label)
		if rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody(otherEmail, httpPGPassword), "", nextTestIP()); rec.Code != http.StatusCreated {
			t.Fatalf("register %s: %d %s", label, rec.Code, rec.Body)
		}
		rec := env.do(http.MethodPost, "/api/v1/auth/login", loginBody(otherEmail, httpPGPassword), "", nextTestIP())
		if rec.Code != http.StatusOK {
			t.Fatalf("login %s: %d %s", label, rec.Code, rec.Body)
		}
		otherCred := decodeCreds(t, rec.Body)
		return otherCred.User.ID, otherCred.AccessToken
	}
	_, secondToken := registerLogin("merchant-second")
	secondAuth := "Bearer " + secondToken
	secondReq := httptest.NewRequest(http.MethodPost, "/api/v1/merchants", strings.NewReader(createBody)).WithContext(ctx)
	secondReq.Header.Set("Authorization", secondAuth)
	secondReq.Header.Set("Idempotency-Key", "merchant-second")
	secondRec := httptest.NewRecorder()
	env.h.ServeHTTP(secondRec, secondReq)
	if secondRec.Code != http.StatusCreated {
		t.Fatalf("create second merchant: %d %s", secondRec.Code, secondRec.Body)
	}
	var secondMerchant struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(secondRec.Body.Bytes(), &secondMerchant); err != nil || secondMerchant.ID == uuid.Nil {
		t.Fatalf("decode second merchant: %+v %v", secondMerchant, err)
	}
	foreign := request(http.MethodPost, "/api/v1/merchants/api-keys", "foreign-issue", fmt.Sprintf(`{"merchant_id":%q,"scopes":["payments:create"]}`, secondMerchant.ID))
	if foreign.Code != http.StatusNotFound {
		t.Fatalf("foreign merchant key issue = %d %s", foreign.Code, foreign.Body)
	}

	viewerID, viewerToken := registerLogin("merchant-viewer")
	if _, err := owner.Exec(ctx, `INSERT INTO auth.user_roles (user_id, role_code, granted_by) VALUES ($1, 'MERCHANT', $1)`, viewerID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO merchants.merchant_members (merchant_id, user_id, member_role) VALUES ($1, $2, 'VIEWER')`, merchant.ID, viewerID); err != nil {
		t.Fatal(err)
	}
	viewerReq := httptest.NewRequest(http.MethodPost, "/api/v1/merchants/api-keys", strings.NewReader(fmt.Sprintf(`{"merchant_id":%q,"scopes":["payments:create"]}`, merchant.ID))).WithContext(ctx)
	viewerReq.Header.Set("Authorization", "Bearer "+viewerToken)
	viewerReq.Header.Set("Idempotency-Key", "viewer-issue")
	viewerRec := httptest.NewRecorder()
	env.h.ServeHTTP(viewerRec, viewerReq)
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("viewer key issue = %d %s", viewerRec.Code, viewerRec.Body)
	}
	if err := Down(ctx, c.owner); err == nil || !strings.Contains(err.Error(), "stage F data exists") {
		t.Fatalf("destructive Stage F downgrade should be refused, got %v", err)
	}
}

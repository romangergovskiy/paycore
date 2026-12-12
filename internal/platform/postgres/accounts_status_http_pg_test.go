package postgres

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	authapp "github.com/romangergovskiy/paycore/internal/auth/application"
	"github.com/romangergovskiy/paycore/internal/platform/config"
)

func TestAccountStatusHTTPPostgres(t *testing.T) {
	ctx, c := startMigrated(t)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	pool, err := Open(ctx, config.Postgres{DSN: c.app, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	env := newAccountsHTTPEnv(t, ctx, pool)
	adminEmail := pgEmail(t, "account-admin")
	admin, err := authapp.BootstrapFirstAdminIn(ctx, env.uow, env.write, adminEmail, httpPGPassword)
	if err != nil {
		t.Fatal(err)
	}
	login := func(email string) string {
		t.Helper()
		rec := env.do(http.MethodPost, "/api/v1/auth/login", loginBody(email, httpPGPassword), "", nextTestIP())
		if rec.Code != http.StatusOK {
			t.Fatalf("login: %d %s", rec.Code, rec.Body)
		}
		return "Bearer " + decodeCreds(t, rec.Body).AccessToken
	}
	adminAuth := login(adminEmail)
	customerEmail := pgEmail(t, "account-owner")
	rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody(customerEmail, httpPGPassword), "", nextTestIP())
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	customerAuth := login(customerEmail)
	var userID uuid.UUID
	if err := app.QueryRow(ctx, "SELECT id FROM auth.users WHERE email = $1", customerEmail).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	post := func(id uuid.UUID, op, key, auth, body string) *httptest.ResponseRecorder {
		path := "/api/v1/admin/accounts/" + id.String() + "/" + op
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", auth)
		req.Header.Set("X-Request-Id", "account-status-test")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		req.RemoteAddr = "192.0.2.1:12345"
		rec := httptest.NewRecorder()
		env.h.ServeHTTP(rec, req)
		return rec
	}
	uow := NewAccountUoW(app)
	id := mustOpen(t, ctx, uow, userID, "PC-HTTP-STATUS").Account.ID
	ledgerBefore := ledgerCounts(t, ctx, app)
	const reason = `{"reason":"reviewed"}`
	assertAuthError(t, post(id, "block", "block", customerAuth, reason), http.StatusForbidden, "FORBIDDEN")
	assertAuthError(t, post(id, "block", "", adminAuth, reason), http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")

	assertAuthError(t, post(id, "block", "block", adminAuth, `{"reason":"bad\u0000reason"}`), http.StatusBadRequest, "INVALID_REQUEST")

	for _, body := range []string{
		`{"Reason":"other","reason":"reviewed"}`,
		`{"reason":"reviewed","Reason":"other"}`,
		`{"reason":"reviewed","reason":"other"}`,
	} {
		assertAuthError(t, post(id, "block", "block", adminAuth, body), http.StatusBadRequest, "INVALID_REQUEST")
	}

	blocked := post(id, "block", "block", adminAuth, reason)
	if blocked.Code != http.StatusOK || decodeAccount(t, blocked.Body).Status != "BLOCKED" {
		t.Fatalf("block = %d %s", blocked.Code, blocked.Body)
	}
	replay := post(id, "block", "block", adminAuth, `{ "reason": "reviewed" }`)
	if replay.Code != http.StatusOK || replay.Header().Get("Idempotent-Replayed") != "true" || decodeAccount(t, replay.Body).Status != "BLOCKED" {
		t.Fatalf("block replay = %d %s", replay.Code, replay.Body)
	}
	assertAuthError(t, post(id, "block", "block", adminAuth, `{"reason":"changed"}`), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	assertAuthError(t, post(id, "block", "already-blocked", adminAuth, reason), http.StatusConflict, "INVALID_STATE")

	var auditActor uuid.UUID
	var before, after, requestID, remote string
	if err := app.QueryRow(ctx, `
		SELECT actor_id, before_state->>'status', after_state->>'status', request_id, host(ip)
		FROM audit.audit_logs WHERE resource_id = $1 AND action = 'ACCOUNT_BLOCKED'`, id,
	).Scan(&auditActor, &before, &after, &requestID, &remote); err != nil {
		t.Fatal(err)
	}
	if auditActor != admin.ID || before != "ACTIVE" || after != "BLOCKED" ||
		requestID != "account-status-test" || remote != "192.0.2.1" {
		t.Fatalf("unexpected audit record: %v %s %s %s %s", auditActor, before, after, requestID, remote)
	}

	// Force the last write to fail after the status, history and audit are
	// inserted. Everything, including the idempotency key, must roll back.
	if _, err := owner.Exec(ctx, "REVOKE INSERT ON platform.outbox_events FROM paycore_app"); err != nil {
		t.Fatal(err)
	}
	failed := post(id, "unblock", "unblock", adminAuth, reason)
	if failed.Code != http.StatusInternalServerError {
		t.Fatalf("failed outbox insert = %d %s", failed.Code, failed.Body)
	}
	if _, err := owner.Exec(ctx, "GRANT INSERT ON platform.outbox_events TO paycore_app"); err != nil {
		t.Fatal(err)
	}
	var audits, events, changes int
	if err := app.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM audit.audit_logs WHERE resource_id = $1),
		       (SELECT count(*) FROM platform.outbox_events WHERE aggregate_id = $1),
		       (SELECT count(*) FROM accounts.account_status_history WHERE account_id = $1)`, id,
	).Scan(&audits, &events, &changes); err != nil || audits != 1 || events != 1 || changes != 2 {
		t.Fatalf("counts after rollback: audit %d, outbox %d, history %d (%v)", audits, events, changes, err)
	}

	unblocked := post(id, "unblock", "unblock", adminAuth, reason)
	if unblocked.Code != http.StatusOK || decodeAccount(t, unblocked.Body).Status != "ACTIVE" {
		t.Fatalf("unblock = %d %s", unblocked.Code, unblocked.Body)
	}
	if _, err := app.Exec(ctx, `
		DELETE FROM platform.idempotency_keys
		 WHERE scope = 'user:' || $1::text
		   AND endpoint = 'POST /api/v1/admin/accounts/{id}/block'
		   AND key = 'block'`, admin.ID.String()); err != nil {
		t.Fatal(err)
	}
	assertAuthError(t, post(id, "block", "block", adminAuth, reason), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	account, err := NewAccounts(app).Get(ctx, id)
	if err != nil || account.Status != "ACTIVE" || account.Version != 2 {
		t.Fatalf("expired replay mutated account: %+v, %v", account, err)
	}

	closed := post(id, "close", "close", adminAuth, reason)
	if closed.Code != http.StatusOK || decodeAccount(t, closed.Body).Status != "CLOSED" {
		t.Fatalf("close = %d %s", closed.Code, closed.Body)
	}
	if got := ledgerCounts(t, ctx, app); got != ledgerBefore {
		t.Fatalf("status writes changed ledger: before=%+v after=%+v", ledgerBefore, got)
	}
	funded := mustOpen(t, ctx, uow, userID, "PC-HTTP-STATUS-FUNDED")
	topupOpened(t, ctx, app, funded, 250)
	assertAuthError(t, post(funded.Account.ID, "close", "funded", adminAuth, reason), http.StatusConflict, "ACCOUNT_NOT_EMPTY")
}

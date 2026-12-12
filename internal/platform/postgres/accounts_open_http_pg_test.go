package postgres

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/romangergovskiy/paycore/internal/platform/config"
)

func TestAccountNumberFormat(t *testing.T) {
	for number, want := range map[int64]string{
		0:                "PC00000000000000000",
		1:                "PC00000000000000018",
		7992739871:       "PC00000079927398713",
		9999999999999999: "PC99999999999999996",
	} {
		if got := formatAccountNumber(number); got != want {
			t.Errorf("formatAccountNumber(%d) = %s; want %s", number, got, want)
		}
	}
}

func TestAccountOpenHTTPPostgres(t *testing.T) {
	ctx, c := startMigratedWith(t, func(ctx context.Context, dsn string) error { return UpTo(ctx, dsn, 9) })
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	pool, err := Open(ctx, config.Postgres{DSN: c.app, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	env := newAccountsHTTPEnv(t, ctx, pool)
	email := pgEmail(t, "account-opener")
	register := env.do(http.MethodPost, "/api/v1/auth/register", registerBody(email, httpPGPassword), "", nextTestIP())
	if register.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", register.Code, register.Body)
	}
	login := env.do(http.MethodPost, "/api/v1/auth/login", loginBody(email, httpPGPassword), "", nextTestIP())
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}
	cred := decodeCreds(t, login.Body)
	post := func(key, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", strings.NewReader(body)).WithContext(ctx)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		env.h.ServeHTTP(rec, req)
		return rec
	}
	auth := "Bearer " + cred.AccessToken
	const valid = `{"currency":"RUB","purpose":"SAVINGS","name":"Travel"}`
	assertAuthError(t, post("open-1", "", valid), http.StatusUnauthorized, "INVALID_TOKEN")
	assertAuthError(t, post("", auth, valid), http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	const unsupported = `{"currency":"USD","purpose":"SAVINGS"}`
	assertAuthError(t, post("unsupported", auth, unsupported), http.StatusUnprocessableEntity, "CURRENCY_NOT_SUPPORTED")
	rejected := post("unsupported", auth, unsupported)
	assertAuthError(t, rejected, http.StatusUnprocessableEntity, "CURRENCY_NOT_SUPPORTED")
	if rejected.Header().Get("Idempotent-Replayed") != "true" || !strings.Contains(rejected.Body.String(), rejected.Header().Get("X-Request-Id")) {
		t.Fatalf("replayed rejection does not carry the current request ID: %s", rejected.Body)
	}
	assertAuthError(t, post("open-1", auth, `{"currency":"RUB","purpose":"SAVINGS","account_number":"custom"}`), http.StatusBadRequest, "INVALID_REQUEST")
	assertAuthError(t, post("open-1", auth, `{"currency":"RUB","purpose":"SAVINGS","name":"bad\u0000name"}`), http.StatusBadRequest, "INVALID_ACCOUNT")

	// Two callers can race with the same key. Both receive the same account;
	// exactly one actually creates it.
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { responses <- post("open-1", auth, valid) }()
	}
	first, second := <-responses, <-responses
	if first.Code != http.StatusCreated || second.Code != http.StatusCreated {
		t.Fatalf("concurrent opens: %d %s, %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if (first.Header().Get("Idempotent-Replayed") == "true") == (second.Header().Get("Idempotent-Replayed") == "true") {
		t.Fatal("expected one replay and one fresh success")
	}
	acc, duplicate := decodeAccount(t, first.Body), decodeAccount(t, second.Body)
	if acc != duplicate || acc.ID == uuid.Nil ||
		!regexp.MustCompile(`^PC[0-9]{17}$`).MatchString(acc.AccountNumber) ||
		acc.Status != "ACTIVE" {
		t.Fatalf("unexpected open responses: %+v %+v", acc, duplicate)
	}
	if acc.Currency != "RUB" || acc.Purpose != "SAVINGS" || acc.Name != "Travel" || acc.CreatedAt.IsZero() {
		t.Fatalf("unexpected account fields: %+v", acc)
	}
	assertAuthError(t, post("open-1", auth, `{"currency":"RUB","purpose":"MAIN"}`), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

	assertAuthError(t, post("open-1", auth, unsupported), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

	reordered := post("open-1", auth, `{ "name": "Travel", "purpose": "SAVINGS", "currency": "RUB" }`)
	if reordered.Code != http.StatusCreated || reordered.Header().Get("Idempotent-Replayed") != "true" || decodeAccount(t, reordered.Body) != acc {
		t.Fatalf("reordered body did not replay the account: %d %s", reordered.Code, reordered.Body)
	}
	assertAuthError(t, post("unsupported", auth, `{"currency":"USD","purpose":"SAVINGS","name":""}`), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

	// Removing the expiring replay row must leave the durable owner key in place.
	if _, err := app.Exec(ctx, `DELETE FROM platform.idempotency_keys
		WHERE scope = 'user:' || $1::text AND endpoint = 'POST /api/v1/accounts' AND key = 'open-1'`, cred.User.ID.String()); err != nil {
		t.Fatal(err)
	}
	assertAuthError(t, post("open-1", auth, valid), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	mustFail(t, ctx, app, `UPDATE accounts.accounts SET open_idempotency_key = NULL WHERE id = $1`, acc.ID)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	otherID := insertUser(t, ctx, owner)
	mustFail(t, ctx, app, `UPDATE accounts.accounts SET user_id = $1 WHERE id = $2`, otherID, acc.ID)

	if err := Down(ctx, c.owner); err == nil || !strings.Contains(err.Error(), "durable keys present") {
		t.Fatalf("roll back populated open keys = %v; want data-presence error", err)
	}

	var accounts, ledgers, history, events int
	if err := app.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM accounts.accounts WHERE user_id = $1),
		       (SELECT count(*) FROM ledger.ledger_accounts WHERE account_id = $2),
		       (SELECT count(*) FROM accounts.account_status_history WHERE account_id = $2),
		       (SELECT count(*) FROM platform.outbox_events WHERE aggregate_id = $2 AND event_type = 'account.opened')`,
		cred.User.ID, acc.ID,
	).Scan(&accounts, &ledgers, &history, &events); err != nil || accounts != 1 || ledgers != 2 || history != 1 || events != 1 {
		t.Fatalf("account %d, ledger pair %d, history %d, outbox %d: %v", accounts, ledgers, history, events, err)
	}
}

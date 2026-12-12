package postgres

import (
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"pgregory.net/rapid"

	accountsapp "github.com/romangergovskiy/paycore/internal/accounts/application"
	accountsdomain "github.com/romangergovskiy/paycore/internal/accounts/domain"
	"github.com/romangergovskiy/paycore/internal/platform/config"
)

func TestTopupDailyLimitArithmetic(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		amounts := rapid.Int64Range(0, math.MaxInt64)
		used := amounts.Draw(t, "used")
		amount := amounts.Draw(t, "amount")
		limit := amounts.Draw(t, "limit")
		sum := new(big.Int).Add(big.NewInt(used), big.NewInt(amount))
		if got, want := exceedsDailyTopup(used, amount, limit), sum.Cmp(big.NewInt(limit)) > 0; got != want {
			t.Fatalf("daily limit for %d + %d > %d: %v; want %v", used, amount, limit, got, want)
		}
	})
}

func TestSimulatorTopupsHTTPPostgres(t *testing.T) {
	ctx, c := startMigrated(t)
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	pool, err := Open(ctx, config.Postgres{DSN: c.app, MaxConns: 6})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	env := newAccountsHTTPEnv(t, ctx, pool)
	email := pgEmail(t, "simulator-customer")
	if rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody(email, httpPGPassword), "", nextTestIP()); rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	login := env.do(http.MethodPost, "/api/v1/auth/login", loginBody(email, httpPGPassword), "", nextTestIP())
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}
	cred := decodeCreds(t, login.Body)
	uow := NewAccountUoW(app)
	first := mustOpen(t, ctx, uow, cred.User.ID, "PC-SIM-1").Account.ID
	second := mustOpen(t, ctx, uow, cred.User.ID, "PC-SIM-2").Account.ID
	blocked := mustOpen(t, ctx, uow, cred.User.ID, "PC-SIM-BLOCKED").Account.ID
	if _, err := accountsapp.BlockIn(ctx, uow, accountsdomain.StatusCommand{ID: blocked, Reason: "test setup", ChangedBy: cred.User.ID}); err != nil {
		t.Fatal(err)
	}
	other := mustOpen(t, ctx, uow, insertUser(t, ctx, owner), "PC-SIM-OTHER").Account.ID

	post := func(id uuid.UUID, key string, amount int64, token string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"account_id":%q,"amount":%d,"currency":"RUB"}`, id.String(), amount)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/simulator/topups", strings.NewReader(body)).WithContext(ctx)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		env.h.ServeHTTP(rec, req)
		return rec
	}
	const singleLimit = 5_000_000
	access := cred.AccessToken
	assertAuthError(t, post(first, "no-token", 1, ""), http.StatusUnauthorized, "INVALID_TOKEN")
	assertAuthError(t, post(first, "", 1, access), http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	assertAuthError(t, post(other, "foreign", 1, access), http.StatusNotFound, "ACCOUNT_NOT_FOUND")
	assertAuthError(t, post(first, "single-limit", singleLimit+1, access), http.StatusUnprocessableEntity, "LIMIT_EXCEEDED")
	assertAuthError(t, post(blocked, "blocked", 1, access), http.StatusUnprocessableEntity, "ACCOUNT_NOT_ACTIVE")
	assertLedgerInvariants(t, ctx, app)

	// A downstream outbox error must roll back the completed ledger and quota.
	if _, err := owner.Exec(ctx, "REVOKE INSERT ON platform.outbox_events FROM paycore_app"); err != nil {
		t.Fatal(err)
	}
	if rec := post(first, "first", singleLimit, access); rec.Code != http.StatusInternalServerError {
		t.Fatalf("outbox failure: %d %s", rec.Code, rec.Body)
	}
	if _, err := owner.Exec(ctx, "GRANT INSERT ON platform.outbox_events TO paycore_app"); err != nil {
		t.Fatal(err)
	}
	if amount, _, _ := accountBalanceRow(t, ctx, app, first); amount != 0 {
		t.Fatalf("rollback left a balance of %d", amount)
	}
	assertLedgerInvariants(t, ctx, app)

	// Three maximum-size requests on two accounts share a 100,000 RUB daily cap.
	targets := []struct {
		id  uuid.UUID
		key string
	}{{first, "first"}, {second, "second"}, {first, "third"}}
	type outcome struct {
		index int
		rec   *httptest.ResponseRecorder
	}
	requests := make(chan outcome, len(targets))
	for i, target := range targets {
		go func() { requests <- outcome{i, post(target.id, target.key, singleLimit, access)} }()
	}
	successes := 0
	var successfulIndex int
	for range targets {
		result := <-requests
		if result.rec.Code == http.StatusCreated {
			successes++
			successfulIndex = result.index
		} else {
			assertAuthError(t, result.rec, http.StatusUnprocessableEntity, "LIMIT_EXCEEDED")
		}
	}
	if successes != 2 {
		t.Fatalf("successful top-ups = %d, want 2", successes)
	}
	done := targets[successfulIndex]
	replay := post(done.id, done.key, singleLimit, access)
	if replay.Code != http.StatusCreated || replay.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("top-up replay: %d %s", replay.Code, replay.Body)
	}
	assertAuthError(t, post(done.id, done.key, singleLimit-1, access), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	if _, err := app.Exec(ctx, `
		DELETE FROM platform.idempotency_keys
		WHERE scope = 'user:' || $1::text AND endpoint = 'POST /api/v1/simulator/topups' AND key = $2`, cred.User.ID.String(), done.key); err != nil {
		t.Fatal(err)
	}
	assertAuthError(t, post(done.id, done.key, singleLimit, access), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

	var used int64
	var completed, failed, journals, events int
	if err := app.QueryRow(ctx, `
		SELECT
		  (SELECT used_amount FROM limits.limit_counters WHERE user_id = $1 AND limit_type = 'DAILY_SIM_TOPUP'),
		  (SELECT count(*) FROM simulator.test_topups WHERE user_id = $1 AND status = 'COMPLETED'),
		  (SELECT count(*) FROM simulator.test_topups WHERE user_id = $1 AND status = 'FAILED'),
		  (SELECT count(*) FROM ledger.journal_transactions WHERE operation = 'SIM_TOPUP'),
		  (SELECT count(*) FROM platform.outbox_events WHERE event_type = 'simulator.topup.completed')`, cred.User.ID,
	).Scan(&used, &completed, &failed, &journals, &events); err != nil {
		t.Fatal(err)
	}
	if used != 2*singleLimit || completed != 2 || failed != 3 || journals != 2 || events != 2 {
		t.Fatalf("unexpected effects: used=%d completed=%d failed=%d journals=%d events=%d", used, completed, failed, journals, events)
	}
	assertLedgerInvariants(t, ctx, app)
}

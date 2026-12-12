package postgres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/romangergovskiy/paycore/internal/platform/config"
	"github.com/romangergovskiy/paycore/internal/transfers"
)

func TestTransfersHTTPPostgres(t *testing.T) {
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

	env := newAccountsHTTPEnv(t, ctx, pool)
	register := func(label string) (uuid.UUID, string) {
		t.Helper()
		email := pgEmail(t, label)
		rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody(email, httpPGPassword), "", nextTestIP())
		if rec.Code != http.StatusCreated {
			t.Fatalf("register: %d %s", rec.Code, rec.Body)
		}
		rec = env.do(http.MethodPost, "/api/v1/auth/login", loginBody(email, httpPGPassword), "", nextTestIP())
		if rec.Code != http.StatusOK {
			t.Fatalf("login: %d %s", rec.Code, rec.Body)
		}
		cred := decodeCreds(t, rec.Body)
		return cred.User.ID, cred.AccessToken
	}
	alice, aliceToken := register("transfer-alice")
	bob, bobToken := register("transfer-bob")
	_, thirdToken := register("transfer-other")
	uow := NewAccountUoW(app)
	from := mustOpen(t, ctx, uow, alice, "PC-TRANSFER-A")
	own := mustOpen(t, ctx, uow, alice, "PC-TRANSFER-A2")
	other := mustOpen(t, ctx, uow, bob, "PC-TRANSFER-B")
	topupOpened(t, ctx, app, from, 1_000_000)
	request := func(method, path, token, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		env.h.ServeHTTP(rec, req)
		return rec
	}
	post := func(sender, receiver uuid.UUID, amount int64, token, key string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"sender_account_id":%q,"receiver_account_id":%q,"amount":%d,"currency":"RUB"}`, sender, receiver, amount)
		return request(http.MethodPost, "/api/v1/transfers", token, key, body)
	}
	get := func(token, path string) *httptest.ResponseRecorder {
		return request(http.MethodGet, "/api/v1/transfers"+path, token, "", "")
	}
	read := func(rec *httptest.ResponseRecorder, status int) transfers.Transfer {
		t.Helper()
		var out transfers.Transfer
		if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.ID == uuid.Nil {
			t.Fatalf("transfer: status=%d body=%s", rec.Code, rec.Body)
		}
		return out
	}
	sender, second, receiver := from.Account.ID, own.Account.ID, other.Account.ID
	assertAuthError(t, post(sender, receiver, 100, "", "anon"), http.StatusUnauthorized, "INVALID_TOKEN")
	assertAuthError(t, post(sender, receiver, 100, aliceToken, ""), http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	assertAuthError(t, post(sender, receiver, 100, bobToken, "foreign"), http.StatusNotFound, "ACCOUNT_NOT_FOUND")
	assertAuthError(t, post(sender, sender, 100, aliceToken, "same"), http.StatusBadRequest, "INVALID_REQUEST")

	ownTransfer := read(post(sender, second, 100_000, aliceToken, "own"), http.StatusCreated)
	if ownTransfer.FeeAmount != 0 || ownTransfer.Status != "COMPLETED" {
		t.Fatalf("own account transfer = %+v", ownTransfer)
	}
	var outgoing int
	if err := app.QueryRow(ctx, "SELECT count(*) FROM limits.limit_counters WHERE user_id = $1 AND limit_type = 'DAILY_OUTGOING'", alice).Scan(&outgoing); err != nil || outgoing != 0 {
		t.Fatalf("own transfer changed outgoing quota: %d, %v", outgoing, err)
	}

	// Fail the last write after posting the journal, consuming quota and writing history.
	if _, err := owner.Exec(ctx, "REVOKE INSERT ON platform.outbox_events FROM paycore_app"); err != nil {
		t.Fatal(err)
	}
	if rec := post(sender, receiver, 800_000, aliceToken, "fault"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("outbox failure: %d %s", rec.Code, rec.Body)
	}
	if _, err := owner.Exec(ctx, "GRANT INSERT ON platform.outbox_events TO paycore_app"); err != nil {
		t.Fatal(err)
	}
	if balance, _, _ := accountBalanceRow(t, ctx, app, sender); balance != 900_000 {
		t.Fatalf("outbox failure changed sender balance: %d", balance)
	}
	assertLedgerInvariants(t, ctx, app)

	type outcome struct {
		key string
		rec *httptest.ResponseRecorder
	}
	done := make(chan outcome, 2)
	for _, key := range []string{"fault", "competing"} {
		go func() { done <- outcome{key, post(sender, receiver, 800_000, aliceToken, key)} }()
	}
	var successful, failed string
	var p2p transfers.Transfer
	for range 2 {
		res := <-done
		if res.rec.Code == http.StatusCreated {
			successful, p2p = res.key, read(res.rec, http.StatusCreated)
		} else {
			assertAuthError(t, res.rec, http.StatusUnprocessableEntity, "INSUFFICIENT_FUNDS")
			failed = res.key
		}
	}
	if successful == "" || failed == "" || p2p.FeeAmount != 4_000 {
		t.Fatalf("overspend race did not produce one P2P transfer: %+v", p2p)
	}
	if balance, _, _ := accountBalanceRow(t, ctx, app, sender); balance != 96_000 {
		t.Fatalf("sender balance after transfer = %d", balance)
	}
	if balance, _, _ := accountBalanceRow(t, ctx, app, receiver); balance != 800_000 {
		t.Fatalf("receiver balance after transfer = %d", balance)
	}
	replay := post(sender, receiver, 800_000, aliceToken, successful)
	if replay.Header().Get("Idempotent-Replayed") != "true" || read(replay, http.StatusCreated).ID != p2p.ID {
		t.Fatalf("unexpected replay: %d %s", replay.Code, replay.Body)
	}
	assertAuthError(t, post(sender, receiver, 1, aliceToken, successful), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	if _, err := app.Exec(ctx, `
		DELETE FROM platform.idempotency_keys
		WHERE scope = 'user:' || $1::text AND endpoint = 'POST /api/v1/transfers' AND key IN ($2,$3)`,
		alice.String(), successful, failed); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{successful, failed} {
		assertAuthError(t, post(sender, receiver, 800_000, aliceToken, key), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	}

	if seen := read(get(bobToken, "/"+p2p.ID.String()), http.StatusOK); seen.ID != p2p.ID {
		t.Fatalf("wrong incoming transfer: %+v", seen)
	}
	assertAuthError(t, get(thirdToken, "/"+p2p.ID.String()), http.StatusNotFound, "TRANSFER_NOT_FOUND")
	assertAuthError(t, get(bobToken, "/"+ownTransfer.ID.String()), http.StatusNotFound, "TRANSFER_NOT_FOUND")
	var failedID uuid.UUID
	if err := app.QueryRow(ctx, "SELECT id FROM transfers.transfers WHERE initiated_by = $1 AND idempotency_key = $2", alice, failed).Scan(&failedID); err != nil {
		t.Fatal(err)
	}
	assertAuthError(t, get(bobToken, "/"+failedID.String()), http.StatusNotFound, "TRANSFER_NOT_FOUND")
	var firstPage struct {
		Transfers []transfers.Transfer `json:"transfers"`
		Next      uuid.UUID            `json:"next_before"`
	}
	rec := get(aliceToken, "?limit=1")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &firstPage) != nil || len(firstPage.Transfers) != 1 || firstPage.Next != firstPage.Transfers[0].ID {
		t.Fatalf("first page: %d %s", rec.Code, rec.Body)
	}
	rec = get(aliceToken, "?limit=100&before="+firstPage.Next.String())
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), firstPage.Next.String()) {
		t.Fatalf("second page repeats anchor: %d %s", rec.Code, rec.Body)
	}

	var used int64
	var journals, history, events int
	if err := app.QueryRow(ctx, `
		SELECT
		  (SELECT used_amount FROM limits.limit_counters WHERE user_id = $1 AND limit_type = 'DAILY_OUTGOING'),
		  (SELECT count(*) FROM ledger.journal_transactions WHERE operation = 'TRANSFER'),
		  (SELECT count(*) FROM transfers.transfer_status_history),
		  (SELECT count(*) FROM platform.outbox_events WHERE event_type = 'transfer.completed')`, alice).
		Scan(&used, &journals, &history, &events); err != nil {
		t.Fatal(err)
	}
	if used != 800_000 || journals != 2 || history != 3 || events != 2 {
		t.Fatalf("effects: used=%d journals=%d history=%d events=%d", used, journals, history, events)
	}
	for _, statement := range []string{
		"UPDATE transfers.transfer_status_history SET created_at = now()",
		"DELETE FROM transfers.transfer_status_history",
		"TRUNCATE transfers.transfer_status_history",
		"UPDATE transfers.transfers SET idempotency_key = 'different'",
		"TRUNCATE transfers.transfers, transfers.transfer_status_history",
	} {
		if _, err := owner.Exec(ctx, statement); sqlState(err) != "P0001" {
			t.Fatalf("history guard for %q: %v", statement, err)
		}
	}

	// Opposite directions contend for the same two balance rows.
	go func() { done <- outcome{"there", post(sender, receiver, 1_000, aliceToken, "there")} }()
	go func() { done <- outcome{"back", post(receiver, sender, 1_000, bobToken, "back")} }()
	for range 2 {
		res := <-done
		read(res.rec, http.StatusCreated)
	}
	assertLedgerInvariants(t, ctx, app)

	// Different source balances still compete for the same user's UTC quota.
	if _, err := app.Exec(ctx, `
		UPDATE limits.limit_counters SET used_amount = 9999000
		WHERE user_id = $1 AND limit_type = 'DAILY_OUTGOING'
		  AND period_start = (now() AT TIME ZONE 'UTC')::date`, alice); err != nil {
		t.Fatal(err)
	}
	go func() { done <- outcome{"quota-a", post(sender, receiver, 1_000, aliceToken, "quota-a")} }()
	go func() { done <- outcome{"quota-b", post(second, receiver, 1_000, aliceToken, "quota-b")} }()
	passed := 0
	for range 2 {
		res := <-done
		if res.rec.Code == http.StatusCreated {
			passed++
		} else {
			assertAuthError(t, res.rec, http.StatusUnprocessableEntity, "LIMIT_EXCEEDED")
		}
	}
	if passed != 1 {
		t.Fatalf("shared outgoing quota allowed %d transfers, want one", passed)
	}

	assertLedgerInvariants(t, ctx, app)
}

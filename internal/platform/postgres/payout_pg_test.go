package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/romangergovskiy/paycore/internal/ledger"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/config"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

func TestPayoutPostgres(t *testing.T) {
	ctx, c := startMigrated(t)
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	peer := mustConnect(t, ctx, c.app)
	defer peer.Close(ctx)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	user := insertUser(t, ctx, owner)
	shop, err := NewMerchantWriter(app)(ctx, merchants.CreateCommand{UserID: user, LegalName: "Shop LLC", DisplayName: "Shop"}, demoRequest(t, idempotency.UserScope(user), merchants.CreateEndpoint, "shop", "{}"))
	if err != nil || shop.Response.ResourceID == nil {
		t.Fatalf("merchant: %v", err)
	}
	merchant := *shop.Response.ResourceID
	buyer := insertUser(t, ctx, owner)
	opened := mustOpen(t, ctx, NewAccountUoW(app), buyer, "PC-REFUND-BUYER")
	topupOpened(t, ctx, app, opened, 20000)
	acc := opened.Account.ID
	keys, err := payments.NewCheckoutTokens(1, map[int][32]byte{1: {1}})
	if err != nil {
		t.Fatal(err)
	}
	create := NewPaymentCreator(app, keys, config.DefaultCheckoutSessionTTL)
	confirm := NewPaymentConfirmer(app, config.DefaultCheckoutHoldTTL)
	capture := NewPaymentCapturer(app)
	newCaptured := func(key string) uuid.UUID {
		t.Helper()
		r, e := create(ctx, PaymentCreateCommand{MerchantID: merchant, Amount: 10000}, demoRequest(t, idempotency.MerchantScope(merchant), PaymentCreateEndpoint, key, `{"amount":10000}`))
		if e != nil || r.Result.Response.ResourceID == nil {
			t.Fatalf("create: %v", e)
		}
		id := *r.Result.Response.ResourceID
		a, e := confirm(ctx, PaymentConfirmCommand{PaymentID: id, UserID: buyer, AccountID: acc, Token: r.Token}, key)
		if e != nil || a.Response.Status != 200 {
			t.Fatalf("confirm: %v", e)
		}
		b, e := capture(ctx, merchant, id, key)
		if e != nil || b.Response.Status != 200 {
			t.Fatalf("capture: %v", e)
		}
		return id
	}

	payment := newCaptured("capture")
	_ = payment
	payout := NewPayoutWriter(app)
	command := func(key string, amount int64) merchants.PayoutCommand {
		return merchants.PayoutCommand{UserID: user, MerchantID: merchant, Amount: amount, Request: demoRequest(t, idempotency.MerchantScope(merchant), merchants.PayoutEndpoint, key, fmt.Sprintf(`{"amount":%d}`, amount))}
	}
	reject := func(cmd merchants.PayoutCommand, code string) {
		t.Helper()
		for i := 0; i < 2; i++ {
			r, e := payout(ctx, cmd)
			if e != nil || r.Response.Status != 422 || !bytes.Contains(r.Response.Body, []byte(code)) || (i == 1 && !r.Replayed) {
				t.Fatalf("rejection: %+v %v", r, e)
			}
		}
	}
	var account uuid.UUID
	if e := app.QueryRow(ctx, `SELECT id FROM accounts.accounts WHERE merchant_id=$1 AND account_purpose='MERCHANT_SETTLEMENT'`, merchant).Scan(&account); e != nil {
		t.Fatal(e)
	}
	if _, e := owner.Exec(ctx, `UPDATE accounts.accounts SET status='BLOCKED' WHERE id=$1`, account); e != nil {
		t.Fatal(e)
	}
	reject(command("blocked", 1), "ACCOUNT_NOT_ACTIVE")
	if _, e := owner.Exec(ctx, `UPDATE accounts.accounts SET status='ACTIVE' WHERE id=$1`, account); e != nil {
		t.Fatal(e)
	}
	cmd := command("rollback", 100)
	if _, e := owner.Exec(ctx, `REVOKE INSERT ON platform.outbox_events FROM paycore_app`); e != nil {
		t.Fatal(e)
	}
	_, e := payout(ctx, cmd)
	if _, g := owner.Exec(ctx, `GRANT INSERT ON platform.outbox_events TO paycore_app`); g != nil {
		t.Fatal(g)
	}
	if e == nil {
		t.Fatal("expected rollback")
	}
	r, e := payout(ctx, cmd)
	if e != nil || r.Response.Status != http.StatusCreated {
		t.Fatalf("payout: %+v %v", r, e)
	}
	replay, e := payout(ctx, cmd)
	if e != nil || !replay.Replayed || !bytes.Equal(r.Response.Body, replay.Response.Body) {
		t.Fatalf("replay: %+v %v", replay, e)
	}
	var before int64
	if e := app.QueryRow(ctx, `SELECT available_amount FROM ledger.account_balances WHERE account_id=$1`, account).Scan(&before); e != nil {
		t.Fatal(e)
	}
	type raceResult struct {
		r idempotency.Result
		e error
	}
	results := make(chan raceResult, 2)
	gate := make(chan struct{})
	same := command("same-key-race", 1)
	for _, writer := range []merchants.Payout{payout, NewPayoutWriter(peer)} {
		go func(writer merchants.Payout) {
			<-gate
			r, e := writer(ctx, same)
			results <- raceResult{r, e}
		}(writer)
	}
	close(gate)
	first, second := <-results, <-results
	if first.e != nil || second.e != nil || first.r.Response.Status != 201 || second.r.Response.Status != 201 ||
		first.r.Replayed == second.r.Replayed || !bytes.Equal(first.r.Response.Body, second.r.Response.Body) ||
		first.r.Response.ResourceID == nil || second.r.Response.ResourceID == nil ||
		*first.r.Response.ResourceID != *second.r.Response.ResourceID {
		t.Fatalf("same key race: %+v %+v", first, second)
	}
	id := *first.r.Response.ResourceID
	for _, query := range []string{
		`SELECT count(*) FROM merchants.payouts WHERE id=$1 AND status='COMPLETED'`,
		`SELECT count(*) FROM ledger.journal_transactions WHERE reference_id=$1 AND reference_type='PAYOUT'`,
		`SELECT count(*) FROM platform.outbox_events
		 WHERE aggregate_type='payout' AND aggregate_id=$1 AND event_type='payout.completed'`,
	} {
		var count int
		if e := app.QueryRow(ctx, query, id).Scan(&count); e != nil || count != 1 {
			t.Fatalf("race count %d: %v", count, e)
		}
	}
	var after int64
	if e := app.QueryRow(ctx, `SELECT available_amount FROM ledger.account_balances WHERE account_id=$1`, account).Scan(&after); e != nil || before-after != 1 {
		t.Fatalf("race balance %d -> %d: %v", before, after, e)
	}
	outsider := cmd
	outsider.UserID = buyer
	if _, e = payout(ctx, outsider); e == nil {
		t.Fatal("unauthorized replay")
	}
	// Consume 1100 through a balanced adjustment, retaining merchant funds.
	var source, loss uuid.UUID
	var sourceBalance int64
	if e := owner.QueryRow(ctx, `SELECT id FROM ledger.ledger_accounts WHERE system_code='SIM_FUNDING_SOURCE' AND currency='RUB'`).Scan(&source); e != nil {
		t.Fatal(e)
	}
	if e := owner.QueryRow(ctx, `SELECT id FROM ledger.ledger_accounts WHERE system_code='OPERATIONAL_LOSSES' AND currency='RUB'`).Scan(&loss); e != nil {
		t.Fatal(e)
	}
	if e := owner.QueryRow(ctx, `SELECT coalesce(sum(balance),0) FROM ledger.system_balance_buckets WHERE ledger_account_id=$1`, source).Scan(&sourceBalance); e != nil {
		t.Fatal(e)
	}
	adjust := func(debit, credit uuid.UUID) {
		t.Helper()
		e := RetryTx(ctx, app, func(ctx context.Context, tx pgx.Tx) error {
			ids := [3]uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
			_, e := ledger.WithValidation(NewLedger(tx)).Post(ctx, ledger.Command{JournalID: ids[0], Operation: ledger.OpAdjustment, ReferenceType: "ADJUSTMENT", ReferenceID: ids[0], AccountingDate: time.Now().UTC(), Entries: []ledger.Entry{
				{ID: ids[1], LedgerAccountID: debit, Type: ledger.Debit, Amount: sourceBalance, Currency: "RUB"},
				{ID: ids[2], LedgerAccountID: credit, Type: ledger.Credit, Amount: sourceBalance, Currency: "RUB"},
			}})
			return e
		})
		if e != nil {
			t.Fatal(e)
		}
	}
	if sourceBalance <= 0 {
		t.Fatal("expected funded source")
	}
	adjust(loss, source)
	reject(command("source-empty", 1), "PAYOUT_SOURCE_INSUFFICIENT")
	assertLedgerInvariants(t, ctx, app)
	adjust(source, loss)
	var available int64
	if e := app.QueryRow(ctx, `SELECT available_amount FROM ledger.account_balances WHERE account_id=$1`, account).Scan(&available); e != nil {
		t.Fatal(e)
	}
	type outcome struct {
		r idempotency.Result
		e error
	}
	done := make(chan outcome, 2)
	start := make(chan struct{})
	for i, fn := range []merchants.Payout{payout, NewPayoutWriter(peer)} {
		c := command(fmt.Sprintf("race-%d", i), available)
		go func(fn merchants.Payout, c merchants.PayoutCommand) {
			<-start
			r, e := fn(ctx, c)
			done <- outcome{r, e}
		}(fn, c)
	}
	close(start)
	counts := map[int]int{}
	for i := 0; i < 2; i++ {
		v := <-done
		if v.e != nil {
			t.Fatal(v.e)
		}
		counts[v.r.Response.Status]++
	}
	if counts[201] != 1 || counts[422] != 1 {
		t.Fatalf("race: %v", counts)
	}
	assertLedgerInvariants(t, ctx, app)
}

func TestPayoutHTTPPostgres(t *testing.T) {
	ctx, c := startMigrated(t)
	pool, err := Open(ctx, config.Postgres{DSN: c.app, MaxConns: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	env := newAccountsHTTPEnv(t, ctx, pool)
	login := func(label string) string {
		t.Helper()
		email := pgEmail(t, label)
		r := env.do(http.MethodPost, "/api/v1/auth/register", registerBody(email, httpPGPassword), "", nextTestIP())
		if r.Code != 201 {
			t.Fatalf("register: %d %s", r.Code, r.Body)
		}
		r = env.do(http.MethodPost, "/api/v1/auth/login", loginBody(email, httpPGPassword), "", nextTestIP())
		if r.Code != 200 {
			t.Fatalf("login: %d %s", r.Code, r.Body)
		}
		return decodeCreds(t, r.Body).AccessToken
	}
	request := func(path, token, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		env.h.ServeHTTP(rec, req)
		return rec
	}
	owner := login("payout-owner")
	r := request("/api/v1/merchants", owner, "onboard", `{"legal_name":"Shop LLC","display_name":"Shop"}`)
	if r.Code != 201 {
		t.Fatalf("onboard: %d %s", r.Code, r.Body)
	}
	var shop struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &shop); err != nil || shop.ID == uuid.Nil {
		t.Fatalf("merchant: %v", err)
	}
	other := login("payout-other")
	r = request("/api/v1/merchants", other, "other", "{\"legal_name\":\"Other LLC\",\"display_name\":\"Other\"}")
	if r.Code != 201 {
		t.Fatalf("other onboard: %d %s", r.Code, r.Body)
	}
	path := fmt.Sprintf("/api/v1/merchants/%s/payouts", shop.ID)
	body := `{"amount":1,"currency":"RUB"}`
	r = request(path, owner, "empty", body)
	if r.Code != 422 {
		t.Fatalf("empty: %d %s", r.Code, r.Body)
	}
	r = request(path, owner, "empty", body)
	if r.Code != 422 || r.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %s", r.Code, r.Body)
	}
	r = request(path, other, "empty", body)
	if r.Code != 403 {
		t.Fatalf("foreign replay: %d %s", r.Code, r.Body)
	}
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	assertLedgerInvariants(t, ctx, app)
}

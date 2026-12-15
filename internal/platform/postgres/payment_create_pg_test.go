package postgres

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/config"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

func TestPaymentLifecyclePostgres(t *testing.T) {
	ctx, c := startMigrated(t)
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	user := insertUser(t, ctx, owner)
	onboard, err := NewMerchantWriter(app)(ctx,
		merchants.CreateCommand{UserID: user, LegalName: "Example LLC", DisplayName: "Example"},
		demoRequest(t, idempotency.UserScope(user), merchants.CreateEndpoint, "shop", "{}"))
	if err != nil || onboard.Response.ResourceID == nil {
		t.Fatalf("onboard merchant: %v", err)
	}

	keys := map[int][32]byte{1: {1}, 2: {2}}
	before, err := payments.NewCheckoutTokens(1, keys)
	if err != nil {
		t.Fatal(err)
	}
	after, err := payments.NewCheckoutTokens(2, keys)
	if err != nil {
		t.Fatal(err)
	}
	cmd := PaymentCreateCommand{MerchantID: *onboard.Response.ResourceID, Amount: 10000}
	scope := idempotency.MerchantScope(cmd.MerchantID)
	req := demoRequest(t, scope, PaymentCreateEndpoint, "once", `{"amount":10000}`)
	created, err := NewPaymentCreator(app, before, config.DefaultCheckoutSessionTTL)(ctx, cmd, req)
	if err != nil || created.Result.Response.Status != http.StatusCreated || created.Token == "" {
		t.Fatalf("payment creation returned status %d: %v", created.Result.Response.Status, err)
	}
	replay, err := NewPaymentCreator(app, after, config.DefaultCheckoutSessionTTL)(ctx, cmd, req)
	if err != nil || !replay.Result.Replayed || replay.Token != created.Token ||
		!bytes.Equal(replay.Result.Response.Body, created.Result.Response.Body) {
		t.Fatalf("payment replay differs after key rotation: %v", err)
	}
	if _, err := NewPaymentCreator(app, after, config.DefaultCheckoutSessionTTL)(ctx, cmd,
		demoRequest(t, scope, PaymentCreateEndpoint, "once", `{"amount":20000}`)); !errors.Is(err, idempotency.ErrKeyReused) {
		t.Fatalf("changed body should conflict: %v", err)
	}

	id := *created.Result.Response.ResourceID
	var hash, response, event []byte
	var buyerUnset bool
	if err := app.QueryRow(ctx, `
		SELECT cs.token_hash, p.customer_account_id IS NULL AND p.customer_user_id IS NULL, idem.response_body, e.payload
		  FROM payments.payments p
		  JOIN payments.checkout_sessions cs ON cs.payment_id = p.id
		  JOIN platform.idempotency_keys idem ON idem.resource_id = p.id
		  JOIN platform.outbox_events e ON e.aggregate_id = p.id AND e.event_type = 'payment.created'
		 WHERE p.id = $1`, id).Scan(&hash, &buyerUnset, &response, &event); err != nil {
		t.Fatal(err)
	}
	if !buyerUnset || !payments.MatchesCheckoutToken(hash, created.Token) ||
		bytes.Contains(response, []byte(created.Token)) || bytes.Contains(event, []byte(created.Token)) {
		t.Fatal("payment creation persisted a credential or attached the buyer")
	}
	assertLedgerInvariants(t, ctx, app)

	buyer := insertUser(t, ctx, owner)
	buyerAccount := mustOpen(t, ctx, NewAccountUoW(app), buyer, "PC-CHECKOUT-BUYER")
	topupOpened(t, ctx, app, buyerAccount, 20000)
	confirm := NewPaymentConfirmer(app, config.DefaultCheckoutHoldTTL)
	confirmation := PaymentConfirmCommand{PaymentID: id, UserID: buyer, AccountID: buyerAccount.Account.ID, Token: created.Token}

	badToken := confirmation
	badToken.Token = strings.Repeat("x", 43)
	if _, err := confirm(ctx, badToken, "wrong-token"); err == nil || !strings.Contains(err.Error(), "CHECKOUT_NOT_FOUND") {
		t.Fatalf("wrong checkout token: %v", err)
	}
	foreign := confirmation
	foreign.UserID = user
	if _, err := confirm(ctx, foreign, "foreign-account"); err == nil || !strings.Contains(err.Error(), "ACCOUNT_NOT_FOUND") {
		t.Fatalf("foreign checkout account: %v", err)
	}
	confirmed, err := confirm(ctx, confirmation, "confirm")
	if err != nil || confirmed.Response.Status != http.StatusOK {
		t.Fatalf("confirmation status %d: %v", confirmed.Response.Status, err)
	}
	confirmed, err = confirm(ctx, confirmation, "confirm")
	if err != nil || !confirmed.Replayed || confirmed.Response.Status != http.StatusOK {
		t.Fatalf("confirmation replay: %+v %v", confirmed, err)
	}
	if _, err := confirm(ctx, confirmation, "different-key"); err == nil || !strings.Contains(err.Error(), "INVALID_STATE") {
		t.Fatalf("second confirmation with fresh key: %v", err)
	}
	var available, reserved, used, journals int64
	var limitPeriodMatches bool
	if err := app.QueryRow(ctx, `
		SELECT b.available_amount, b.reserved_amount, l.used_amount,
		       (SELECT count(*) FROM ledger.journal_transactions WHERE reference_id = (SELECT hold_id FROM payments.payments WHERE id = $1) AND operation = 'HOLD_PLACE'),
		       l.period_start = (SELECT authorized_limit_period FROM payments.payments WHERE id = $1)
		  FROM ledger.account_balances b
		  JOIN limits.limit_counters l ON l.user_id = $2 AND l.limit_type = 'DAILY_OUTGOING'
		 WHERE b.account_id = $3`, id, buyer, confirmation.AccountID).Scan(&available, &reserved, &used, &journals, &limitPeriodMatches); err != nil {
		t.Fatal(err)
	}
	if available != 10000 || reserved != 10000 || used != 10000 || journals != 1 || !limitPeriodMatches {
		t.Fatalf("after hold: available=%d reserved=%d used=%d journals=%d", available, reserved, used, journals)
	}

	cmd.Amount = 15000
	unfunded, err := NewPaymentCreator(app, before, config.DefaultCheckoutSessionTTL)(ctx, cmd, demoRequest(t, scope, PaymentCreateEndpoint, "unfunded", `{"amount":15000}`))
	if err != nil || unfunded.Result.Response.Status != http.StatusCreated {
		t.Fatalf("create unfunded payment: %v", err)
	}
	confirmation.PaymentID = *unfunded.Result.Response.ResourceID
	confirmation.Token = unfunded.Token
	failed, err := confirm(ctx, confirmation, "unfunded")
	if err != nil || failed.Response.Status != http.StatusUnprocessableEntity ||
		!bytes.Contains(failed.Response.Body, []byte("INSUFFICIENT_FUNDS")) {
		t.Fatalf("unfunded confirmation: %+v %v", failed, err)
	}
	var status string
	if err := app.QueryRow(ctx, `
		SELECT p.status || '/' || cs.status FROM payments.payments p
		JOIN payments.checkout_sessions cs ON cs.payment_id = p.id WHERE p.id = $1
		AND NOT EXISTS (SELECT 1 FROM ledger.holds WHERE reference_id = p.id)
	`, confirmation.PaymentID).Scan(&status); err != nil || status != "FAILED/FAILED" {
		t.Fatalf("failed payment should have no journal: %s %v", status, err)
	}
	capture := NewPaymentCapturer(app)
	if _, err := capture(ctx, user, id, "foreign-capture"); err == nil || !strings.Contains(err.Error(), "PAYMENT_NOT_FOUND") {
		t.Fatalf("foreign merchant capture: %v", err)
	}
	captured, err := capture(ctx, cmd.MerchantID, id, "capture")
	if err != nil || captured.Response.Status != http.StatusOK {
		t.Fatalf("capture status %d: %v", captured.Response.Status, err)
	}
	captured, err = capture(ctx, cmd.MerchantID, id, "capture")
	if err != nil || !captured.Replayed || captured.Response.Status != http.StatusOK {
		t.Fatalf("capture replay: %+v %v", captured, err)
	}
	if _, err := capture(ctx, cmd.MerchantID, id, "capture-again"); err == nil || !strings.Contains(err.Error(), "INVALID_STATE") {
		t.Fatalf("second capture with fresh key: %v", err)
	}
	var merchantBalance, capturedAmount, fee, holdBalance int64
	var holdStatus string
	if err := app.QueryRow(ctx, `
		SELECT b.available_amount, p.captured_amount, p.fee_amount, cb.reserved_amount, h.status
		FROM payments.payments p
		JOIN ledger.holds h ON h.id = p.hold_id
		JOIN ledger.account_balances b ON b.account_id = p.merchant_account_id
		JOIN ledger.account_balances cb ON cb.account_id = p.customer_account_id
		WHERE p.id = $1 AND p.status = 'CAPTURED'`, id).Scan(&merchantBalance, &capturedAmount, &fee, &holdBalance, &holdStatus); err != nil {
		t.Fatal(err)
	}
	if capturedAmount != 10000 || fee != 1000 || merchantBalance != capturedAmount-fee || holdBalance != 0 || holdStatus != "CAPTURED" {
		t.Fatalf("capture balances: merchant=%d captured=%d fee=%d reserved=%d hold=%s", merchantBalance, capturedAmount, fee, holdBalance, holdStatus)
	}
	cmd.Amount = 10000
	next, err := NewPaymentCreator(app, before, config.DefaultCheckoutSessionTTL)(ctx, cmd, demoRequest(t, scope, PaymentCreateEndpoint, "tariff", `{"amount":10000}`))
	if err != nil || next.Result.Response.Status != http.StatusCreated {
		t.Fatalf("create payment under original tariff: %v", err)
	}
	confirmation.PaymentID = *next.Result.Response.ResourceID
	confirmation.Token = next.Token
	if r, err := confirm(ctx, confirmation, "confirm-tariff"); err != nil || r.Response.Status != http.StatusOK {
		t.Fatalf("confirm payment before tariff change: %v", err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO commissions.commission_tariffs
		 (id, tariff_code, version, operation_type, merchant_id, currency, rate_bp,
		  fixed_amount, min_amount, max_amount, rounding_mode, valid_from)
		VALUES ($1, 'TEST_CAPTURE_TARIFF', 1, 'PAYMENT', $2, 'RUB', 0,
		  10000, 0, 10000, 'HALF_UP', statement_timestamp())`, mustNewID(t), cmd.MerchantID); err != nil {
		t.Fatal(err)
	}
	rejected, err := capture(ctx, cmd.MerchantID, confirmation.PaymentID, "reject-fee")
	if err != nil || rejected.Response.Status != http.StatusUnprocessableEntity ||
		!bytes.Contains(rejected.Response.Body, []byte("FEE_EXCEEDS_PAYMENT")) {
		t.Fatalf("capture fee rejection: %+v %v", rejected, err)
	}
	rejected, err = capture(ctx, cmd.MerchantID, confirmation.PaymentID, "reject-fee")
	if err != nil || !rejected.Replayed || rejected.Response.Status != http.StatusUnprocessableEntity {
		t.Fatalf("capture fee rejection replay: %+v %v", rejected, err)
	}
	var attempts int
	if err := app.QueryRow(ctx, `
		SELECT p.status || '/' || h.status,
		       (SELECT count(*) FROM payments.payment_attempts WHERE payment_id = p.id AND operation = 'CAPTURE')
		FROM payments.payments p JOIN ledger.holds h ON h.id = p.hold_id
		WHERE p.id = $1 AND NOT EXISTS (
			SELECT 1 FROM ledger.journal_transactions WHERE reference_id = h.id AND operation = 'HOLD_CAPTURE')
	`, confirmation.PaymentID).Scan(&status, &attempts); err != nil || status != "AUTHORIZED/ACTIVE" || attempts != 1 {
		t.Fatalf("failure must preserve the hold: status=%q attempts=%d err=%v", status, attempts, err)
	}

	// Simulate a checkout expiring while confirmation waits on an account lock.
	expiring, err := NewPaymentCreator(app, before, config.DefaultCheckoutSessionTTL)(ctx, cmd, demoRequest(t, scope, PaymentCreateEndpoint, "expiring", `{"amount":10000}`))
	if err != nil || expiring.Result.Response.Status != http.StatusUnprocessableEntity {
		t.Fatalf("the new tariff must reject a payment of the same size: %v", err)
	}
	cmd.Amount = 20000
	expiring, err = NewPaymentCreator(app, before, config.DefaultCheckoutSessionTTL)(ctx, cmd, demoRequest(t, scope, PaymentCreateEndpoint, "expiring-large", `{"amount":20000}`))
	if err != nil || expiring.Result.Response.Status != http.StatusCreated {
		t.Fatalf("create expiring checkout: %v", err)
	}
	confirmation.PaymentID = *expiring.Result.Response.ResourceID
	confirmation.Token = expiring.Token
	var expires time.Time
	if err := owner.QueryRow(ctx, `
		UPDATE payments.checkout_sessions SET expires_at = clock_timestamp() + interval '2 seconds'
		WHERE payment_id = $1 RETURNING expires_at`, confirmation.PaymentID).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	lock, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx)
	if _, err := lock.Exec(ctx, `SELECT id FROM accounts.accounts WHERE id = $1 FOR UPDATE`, confirmation.AccountID); err != nil {
		t.Fatal(err)
	}
	appPID := int32(app.PgConn().PID())
	done := make(chan error, 1)
	go func() {
		_, err := confirm(ctx, confirmation, "expire-while-blocked")
		done <- err
	}()
	for {
		var blocked bool
		if err := lock.QueryRow(ctx, `SELECT cardinality(pg_blocking_pids($1)) > 0`, appPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Until(expires) < 100*time.Millisecond {
			t.Fatal("confirmation did not block on the buyer account before expiry")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := lock.Exec(ctx, `SELECT pg_sleep_until($1::timestamptz)`, expires.Add(10*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "CHECKOUT_EXPIRED") {
		t.Fatalf("blocked checkout should expire before posting: %v", err)
	}
	assertLedgerInvariants(t, ctx, app)
}

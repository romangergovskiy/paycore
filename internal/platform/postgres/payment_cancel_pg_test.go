package postgres

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/config"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

func TestPaymentCancellationPostgres(t *testing.T) {
	ctx, c := startMigrated(t)
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	user := insertUser(t, ctx, owner)
	shop, err := NewMerchantWriter(app)(ctx, merchants.CreateCommand{UserID: user, LegalName: "Shop LLC", DisplayName: "Shop"},
		demoRequest(t, idempotency.UserScope(user), merchants.CreateEndpoint, "shop", "{}"))
	if err != nil || shop.Response.ResourceID == nil {
		t.Fatalf("merchant onboarding: %v", err)
	}
	merchant := *shop.Response.ResourceID
	buyer := insertUser(t, ctx, owner)
	opened := mustOpen(t, ctx, NewAccountUoW(app), buyer, "PC-CANCEL-BUYER")
	topupOpened(t, ctx, app, opened, 20000)
	acc := opened.Account.ID
	keys, err := payments.NewCheckoutTokens(1, map[int][32]byte{1: {1}})
	if err != nil {
		t.Fatal(err)
	}
	create := NewPaymentCreator(app, keys, config.DefaultCheckoutSessionTTL)
	confirm := NewPaymentConfirmer(app, config.DefaultCheckoutHoldTTL)
	cancel := NewPaymentCanceller(app)
	expire := NewPaymentExpirer(app)
	newPayment := func(key string, authorize bool) uuid.UUID {
		t.Helper()
		cmd := PaymentCreateCommand{MerchantID: merchant, Amount: 10000}
		created, err := create(ctx, cmd, demoRequest(t, idempotency.MerchantScope(merchant), PaymentCreateEndpoint, key, `{"amount":10000}`))
		if err != nil || created.Result.Response.Status != http.StatusCreated || created.Result.Response.ResourceID == nil {
			t.Fatalf("create %s: %v", key, err)
		}
		id := *created.Result.Response.ResourceID
		if authorize {
			r, err := confirm(ctx, PaymentConfirmCommand{PaymentID: id, UserID: buyer, AccountID: acc, Token: created.Token}, key)
			if err != nil || r.Response.Status != http.StatusOK {
				t.Fatalf("confirm %s: %v (status %d)", key, err, r.Response.Status)
			}
		}
		return id
	}
	assertHold := func(id uuid.UUID, reason, holdStatus string, available, reserved, used, journals int64) {
		t.Helper()
		var gotReason, gotHold string
		var gotAvailable, gotReserved, gotUsed, gotJournals int64
		err := app.QueryRow(ctx, `SELECT coalesce(p.cancel_reason,''),h.status,b.available_amount,b.reserved_amount,l.used_amount,
   (SELECT count(*) FROM ledger.journal_transactions j WHERE j.reference_id=h.id AND j.operation='HOLD_RELEASE')
   FROM payments.payments p JOIN ledger.holds h ON h.id=p.hold_id
   JOIN ledger.account_balances b ON b.account_id=h.account_id
   JOIN limits.limit_counters l ON l.user_id=p.customer_user_id AND l.period_start=p.authorized_limit_period
    AND l.currency='RUB' AND l.limit_type='DAILY_OUTGOING' WHERE p.id=$1`, id).
			Scan(&gotReason, &gotHold, &gotAvailable, &gotReserved, &gotUsed, &gotJournals)
		if err != nil || gotReason != reason || gotHold != holdStatus || gotAvailable != available || gotReserved != reserved ||
			gotUsed != used || gotJournals != journals {
			t.Fatalf("reason=%q hold=%q available=%d reserved=%d used=%d releases=%d err=%v",
				gotReason, gotHold, gotAvailable, gotReserved, gotUsed, gotJournals, err)
		}
		assertLedgerInvariants(t, ctx, app)
	}

	active := newPayment("void", true)
	if _, err := cancel(ctx, user, active, "foreign"); err == nil || !strings.Contains(err.Error(), "PAYMENT_NOT_FOUND") {
		t.Fatalf("foreign payment: %v", err)
	}
	if changed, err := expire(ctx, active); err != nil || changed {
		t.Fatalf("fresh hold expiration: %v %v", changed, err)
	}
	if _, err := owner.Exec(ctx, `REVOKE INSERT ON platform.outbox_events FROM paycore_app`); err != nil {
		t.Fatal(err)
	}
	if _, err := cancel(ctx, merchant, active, "void"); err == nil {
		t.Fatal("void unexpectedly committed without outbox")
	}
	if _, err := owner.Exec(ctx, `GRANT INSERT ON platform.outbox_events TO paycore_app`); err != nil {
		t.Fatal(err)
	}
	assertHold(active, "", "ACTIVE", 10000, 10000, 10000, 0)
	voided, err := cancel(ctx, merchant, active, "void")
	if err != nil || voided.Response.Status != http.StatusOK {
		t.Fatalf("void: %+v %v", voided, err)
	}
	replayed, err := cancel(ctx, merchant, active, "void")
	if err != nil || !replayed.Replayed || !bytes.Equal(voided.Response.Body, replayed.Response.Body) {
		t.Fatalf("void replay: %+v %v", replayed, err)
	}
	if _, err := cancel(ctx, merchant, active, "fresh-key"); err == nil || !strings.Contains(err.Error(), "INVALID_STATE") {
		t.Fatalf("second void: %v", err)
	}
	assertHold(active, "VOIDED", "RELEASED", 20000, 0, 0, 1)

	expiry := newPayment("expire", true)
	if _, err := owner.Exec(ctx, `UPDATE ledger.holds SET expires_at=now()-interval '1 second' WHERE reference_id=$1`, expiry); err != nil {
		t.Fatal(err)
	}
	if count, err := ExpireDuePayments(ctx, app); err != nil || count != 1 {
		t.Fatalf("due hold batch: %d %v", count, err)
	}
	if changed, err := expire(ctx, expiry); err != nil || changed {
		t.Fatalf("expired hold retry: %v %v", changed, err)
	}
	assertHold(expiry, "AUTH_EXPIRED", "EXPIRED", 20000, 0, 0, 1)

	// Merchant requests arriving before the scheduler must expire due resources.
	for _, authorized := range []bool{false, true} {
		key := "merchant-expired-checkout"
		if authorized {
			key = "merchant-expired-hold"
		}
		id := newPayment(key, authorized)
		if authorized {
			if _, err := owner.Exec(ctx, `UPDATE ledger.holds SET expires_at=now()-interval '1 second' WHERE reference_id=$1`, id); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := owner.Exec(ctx, `UPDATE payments.checkout_sessions SET created_at=now()-interval '1 hour', expires_at=now()-interval '1 minute' WHERE payment_id=$1`, id); err != nil {
				t.Fatal(err)
			}
		}
		r, err := cancel(ctx, merchant, id, key)
		if err != nil || r.Response.Status != http.StatusOK {
			t.Fatalf("expired cancel: %+v %v", r, err)
		}
		replay, err := cancel(ctx, merchant, id, key)
		if err != nil || !replay.Replayed || !bytes.Equal(r.Response.Body, replay.Response.Body) {
			t.Fatalf("expired replay: %+v %v", replay, err)
		}
		var reason string
		var voids int
		if err := app.QueryRow(ctx, `SELECT cancel_reason,(SELECT count(*) FROM payments.payment_attempts WHERE payment_id=$1 AND operation='VOID' AND status='SUCCEEDED') FROM payments.payments WHERE id=$1`, id).Scan(&reason, &voids); err != nil {
			t.Fatal(err)
		}
		if voids != 0 {
			t.Fatal("expired payment recorded successful void")
		}
		if authorized {
			assertHold(id, "AUTH_EXPIRED", "EXPIRED", 20000, 0, 0, 1)
		} else {
			var status string
			if err := app.QueryRow(ctx, `SELECT status FROM payments.checkout_sessions WHERE payment_id=$1`, id).Scan(&status); err != nil || reason != "CHECKOUT_EXPIRED" || status != "EXPIRED" {
				t.Fatalf("checkout: %q %q %v", reason, status, err)
			}
		}
		if changed, err := expire(ctx, id); err != nil || changed {
			t.Fatalf("scheduler after merchant expiry: %v %v", changed, err)
		}
		assertLedgerInvariants(t, ctx, app)
	}

	// Hold the L7 row until the authorization expires during posting.
	blocked := newPayment("blocked-expiry", true)
	var deadline time.Time
	if err := owner.QueryRow(ctx, `UPDATE ledger.holds SET expires_at=clock_timestamp()+interval '1 second'
	  WHERE reference_id=$1 RETURNING expires_at`, blocked).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	lock, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx)
	if _, err := lock.Exec(ctx, `SELECT id FROM ledger.holds WHERE reference_id=$1 FOR UPDATE`, blocked); err != nil {
		t.Fatal(err)
	}
	type cancelOutcome struct {
		result idempotency.Result
		err    error
	}
	finished := make(chan cancelOutcome, 1)
	appPID, ownerPID := int32(app.PgConn().PID()), int32(owner.PgConn().PID())
	go func() {
		r, err := cancel(ctx, merchant, blocked, "blocked-expiry")
		finished <- cancelOutcome{r, err}
	}()
	for {
		var waiting bool
		if err := lock.QueryRow(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1))`,
			appPID, ownerPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Until(deadline) <= 100*time.Millisecond {
			t.Fatal("cancel did not block on the hold before expiry")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := lock.Exec(ctx, `SELECT pg_sleep_until($1::timestamptz)`, deadline.Add(10*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	out := <-finished
	if out.err != nil || out.result.Response.Status != http.StatusOK {
		t.Fatalf("blocked cancel: %+v", out)
	}
	assertHold(blocked, "AUTH_EXPIRED", "EXPIRED", 20000, 0, 0, 1)
	replay, err := cancel(ctx, merchant, blocked, "blocked-expiry")
	if err != nil || !replay.Replayed || !bytes.Equal(out.result.Response.Body, replay.Response.Body) {
		t.Fatalf("blocked replay: %+v %v", replay, err)
	}

	// Move the authorization and usage to yesterday, leaving today's counter
	// in place. Release must not rewrite either day's counter across UTC midnight.
	old := newPayment("old-limit", true)
	if _, err := owner.Exec(ctx, `UPDATE limits.limit_counters SET period_start=period_start-1
   WHERE user_id=$1 AND currency='RUB' AND limit_type='DAILY_OUTGOING'`, buyer); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE payments.payments SET authorized_limit_period=authorized_limit_period-1 WHERE id=$1`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE ledger.holds SET limit_period_start=limit_period_start-1,expires_at=now()-interval '1 second'
  WHERE reference_id=$1`, old); err != nil {
		t.Fatal(err)
	}
	if n, err := ExpireDuePayments(ctx, app); err != nil || n != 1 {
		t.Fatalf("old period expiry: %d %v", n, err)
	}
	assertHold(old, "AUTH_EXPIRED", "EXPIRED", 20000, 0, 10000, 1)

	for _, tc := range []struct {
		key, reason, session string
		byScheduler          bool
	}{
		{"cancel-unpaid", "MERCHANT_CANCELLED", "CANCELLED", false},
		{"expire-unpaid", "CHECKOUT_EXPIRED", "EXPIRED", true},
	} {
		id := newPayment(tc.key, false)
		if tc.byScheduler {
			if _, err := owner.Exec(ctx, `UPDATE payments.checkout_sessions SET created_at=now()-interval '1 hour',
    expires_at=now()-interval '1 minute' WHERE payment_id=$1`, id); err != nil {
				t.Fatal(err)
			}
			if count, err := ExpireDuePayments(ctx, app); err != nil || count != 1 {
				t.Fatalf("checkout expiry batch: %d %v", count, err)
			}
		} else if r, err := cancel(ctx, merchant, id, tc.key); err != nil || r.Response.Status != http.StatusOK {
			t.Fatalf("cancel unpaid: %v", err)
		}
		var reason, session string
		err := app.QueryRow(ctx, `SELECT p.cancel_reason,s.status FROM payments.payments p
   JOIN payments.checkout_sessions s ON s.payment_id=p.id
   WHERE p.id=$1 AND p.hold_id IS NULL AND p.status='CANCELLED'`, id).Scan(&reason, &session)
		if err != nil || reason != tc.reason || session != tc.session {
			t.Fatalf("unpaid: %q %q %v", reason, session, err)
		}
		assertLedgerInvariants(t, ctx, app)
	}
	// Different physical connections race for the same payment row.
	racing := newPayment("race", true)
	peer := mustConnect(t, ctx, c.app)
	defer peer.Close(ctx)
	start := make(chan struct{})
	type outcome struct {
		result idempotency.Result
		err    error
	}
	done := make(chan outcome, 2)
	go func() { <-start; r, e := cancel(ctx, merchant, racing, "race-void"); done <- outcome{r, e} }()
	go func() {
		<-start
		r, e := NewPaymentCapturer(peer)(ctx, merchant, racing, "race-capture")
		done <- outcome{r, e}
	}()
	close(start)
	wins := 0
	for i := 0; i < 2; i++ {
		v := <-done
		if v.err == nil && v.result.Response.Status == http.StatusOK {
			wins++
			continue
		}
		if v.err == nil || !strings.Contains(v.err.Error(), "INVALID_STATE") {
			t.Fatalf("capture/void race: %+v", v)
		}
	}
	var finals int
	if err := app.QueryRow(ctx, `SELECT count(*) FROM ledger.journal_transactions j
  JOIN payments.payments p ON p.hold_id=j.reference_id WHERE p.id=$1 AND j.operation IN('HOLD_CAPTURE','HOLD_RELEASE')`, racing).Scan(&finals); err != nil || wins != 1 || finals != 1 {
		t.Fatalf("capture/void race: wins=%d final journals=%d err=%v", wins, finals, err)
	}
	assertLedgerInvariants(t, ctx, app)

}

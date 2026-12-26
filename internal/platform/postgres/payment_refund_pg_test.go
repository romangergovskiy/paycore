package postgres

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/config"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

func TestPaymentRefundPostgres(t *testing.T) {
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
	command := func(id uuid.UUID, key string, amount int64) payments.RefundCommand {
		return payments.RefundCommand{MerchantID: merchant, PaymentID: id, Amount: amount, Request: demoRequest(t, idempotency.MerchantScope(merchant), payments.RefundEndpoint, key, fmt.Sprintf(`{"payment_id":"%s","amount":%d}`, id, amount))}
	}
	refund := NewPaymentRefunder(app)
	success := func(cmd payments.RefundCommand) idempotency.Result {
		t.Helper()
		r, e := refund(ctx, cmd)
		if e != nil || r.Response.Status != http.StatusCreated {
			t.Fatalf("refund: %+v %v", r, e)
		}
		return r
	}
	reject := func(cmd payments.RefundCommand, code string) {
		t.Helper()
		for i := 0; i < 2; i++ {
			r, e := refund(ctx, cmd)
			if e != nil || r.Response.Status != 422 || !bytes.Contains(r.Response.Body, []byte(code)) || (i == 1 && !r.Replayed) {
				t.Fatalf("reject %s: %+v %v", code, r, e)
			}
		}
		var n int
		if e := app.QueryRow(ctx, `SELECT count(*) FROM payments.refunds r WHERE payment_id=$1 AND idempotency_key=$2 AND status='FAILED' AND failure_code=$3 AND NOT EXISTS (SELECT 1 FROM ledger.journal_transactions j WHERE j.reference_id=r.id)`, cmd.PaymentID, cmd.Request.Key, code).Scan(&n); e != nil || n != 1 {
			t.Fatalf("failed refund journal: %d %v", n, e)
		}
	}
	first := newCaptured("first")
	second := newCaptured("second")
	// Both captures leave 18000 available, including the original fees.
	setStatus := func(id uuid.UUID, status string) {
		t.Helper()
		if _, e := owner.Exec(ctx, `UPDATE accounts.accounts SET status=$2,closed_at=CASE WHEN $2='CLOSED' THEN now() ELSE NULL END WHERE id=$1`, id, status); e != nil {
			t.Fatal(e)
		}
	}
	setStatus(acc, "CLOSED")
	reject(command(first, "closed", 1), "ACCOUNT_NOT_ACTIVE")
	setStatus(acc, "BLOCKED")
	var shopAccount uuid.UUID
	if e := app.QueryRow(ctx, `SELECT merchant_account_id FROM payments.payments WHERE id=$1`, first).Scan(&shopAccount); e != nil {
		t.Fatal(e)
	}
	setStatus(shopAccount, "BLOCKED")
	reject(command(first, "blocked-shop", 1), "ACCOUNT_NOT_ACTIVE")
	setStatus(shopAccount, "ACTIVE")
	cmd := command(first, "full", 10000)
	if _, e := owner.Exec(ctx, `REVOKE INSERT ON platform.outbox_events FROM paycore_app`); e != nil {
		t.Fatal(e)
	}
	_, rollbackErr := refund(ctx, cmd)
	if _, e := owner.Exec(ctx, `GRANT INSERT ON platform.outbox_events TO paycore_app`); e != nil {
		t.Fatal(e)
	}
	if rollbackErr == nil {
		t.Fatal("refund committed without outbox")
	}
	var count int
	if e := app.QueryRow(ctx, `SELECT count(*) FROM payments.refunds WHERE payment_id=$1 AND idempotency_key='full'`, first).Scan(&count); e != nil || count != 0 {
		t.Fatalf("rollback: %d %v", count, e)
	}
	original := success(cmd)
	var fullStatus string
	if e := app.QueryRow(ctx, `SELECT status FROM payments.payments WHERE id=$1`, first).Scan(&fullStatus); e != nil || fullStatus != "REFUNDED" {
		t.Fatalf("full refund: %s %v", fullStatus, e)
	}
	replay := success(cmd)
	if !replay.Replayed || !bytes.Equal(original.Response.Body, replay.Response.Body) {
		t.Fatal("refund replay mismatch")
	}
	// Expired idempotency records must not permit a second refund with the same merchant key.
	if _, e := app.Exec(ctx, `DELETE FROM platform.idempotency_keys WHERE scope=$1 AND endpoint=$2 AND key=$3`, cmd.Request.Scope, cmd.Request.Endpoint, cmd.Request.Key); e != nil {
		t.Fatal(e)
	}
	if _, e := refund(ctx, cmd); e == nil {
		t.Fatal("duplicate after cleanup accepted")
	}
	reject(command(second, "insufficient", 10000), "MERCHANT_INSUFFICIENT_FUNDS")
	setStatus(acc, "ACTIVE")
	type outcome struct {
		r idempotency.Result
		e error
	}
	race := func(a, b payments.RefundCommand, code string) {
		t.Helper()
		start := make(chan struct{})
		done := make(chan outcome, 2)
		for i, fn := range []payments.Refund{refund, NewPaymentRefunder(peer)} {
			cmd := []payments.RefundCommand{a, b}[i]
			go func(fn payments.Refund, cmd payments.RefundCommand) {
				<-start
				r, e := fn(ctx, cmd)
				done <- outcome{r, e}
			}(fn, cmd)
		}
		close(start)
		successes, rejections := 0, 0
		for i := 0; i < 2; i++ {
			v := <-done
			if v.e != nil {
				t.Fatalf("refund race: %+v", v)
			}
			switch {
			case v.r.Response.Status == 201:
				successes++
			case v.r.Response.Status == 422 && bytes.Contains(v.r.Response.Body, []byte(code)):
				rejections++
			default:
				t.Fatalf("refund race: %+v", v)
			}
		}
		if successes != 1 || rejections != 1 {
			t.Fatalf("race: %d successes, %d rejections", successes, rejections)
		}
	}
	race(command(second, "partial-a", 6000), command(second, "partial-b", 6000), "REFUND_EXCEEDS_CAPTURED")
	success(command(second, "single", 2000))
	reject(command(second, "excess", 2001), "REFUND_EXCEEDS_CAPTURED")
	var status string
	var refunded, fee, buyerBalance, merchantBalance int64
	if e := app.QueryRow(ctx, `SELECT p.status,p.refunded_amount,p.fee_amount,b.available_amount,m.available_amount
 FROM payments.payments p JOIN ledger.account_balances b ON b.account_id=p.customer_account_id
 JOIN ledger.account_balances m ON m.account_id=p.merchant_account_id WHERE p.id=$1`, second).Scan(&status, &refunded, &fee, &buyerBalance, &merchantBalance); e != nil || status != "PARTIALLY_REFUNDED" || refunded != 8000 || fee != 1000 || buyerBalance != 18000 || merchantBalance != 0 {
		t.Fatalf("balances: %s %d %d %d %d %v", status, refunded, fee, buyerBalance, merchantBalance, e)
	}
	assertLedgerInvariants(t, ctx, app)
	// S-07: two distinct payments compete for the same merchant balance.
	topupOpened(t, ctx, app, opened, 20000)
	third := newCaptured("third")
	fourth := newCaptured("fourth")
	race(command(third, "s07-a", 10000), command(fourth, "s07-b", 10000), "MERCHANT_INSUFFICIENT_FUNDS")
	assertLedgerInvariants(t, ctx, app)
}

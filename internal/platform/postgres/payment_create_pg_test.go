package postgres

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"github.com/romangergovskiy/paycore/internal/merchants"
	"github.com/romangergovskiy/paycore/internal/payments"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

func TestPaymentCreatePostgres(t *testing.T) {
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
	created, err := NewPaymentCreator(app, before)(ctx, cmd, req)
	if err != nil || created.Result.Response.Status != http.StatusCreated || created.Token == "" {
		t.Fatalf("payment creation returned status %d: %v", created.Result.Response.Status, err)
	}
	replay, err := NewPaymentCreator(app, after)(ctx, cmd, req)
	if err != nil || !replay.Result.Replayed || replay.Token != created.Token ||
		!bytes.Equal(replay.Result.Response.Body, created.Result.Response.Body) {
		t.Fatalf("payment replay differs after key rotation: %v", err)
	}
	if _, err := NewPaymentCreator(app, after)(ctx, cmd,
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
}

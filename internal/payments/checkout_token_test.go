package payments

import (
	"testing"

	"github.com/google/uuid"
)

func TestCheckoutTokenReplayAcrossRotation(t *testing.T) {
	id := uuid.MustParse("01900000-0000-7000-8000-000000000001")
	otherID := uuid.MustParse("01900000-0000-7000-8000-000000000002")
	keys := map[int][32]byte{1: {1}, 2: {2}}
	before, err := NewCheckoutTokens(1, keys)
	if err != nil {
		t.Fatal(err)
	}
	after, err := NewCheckoutTokens(2, keys)
	if err != nil {
		t.Fatal(err)
	}
	token, err := before.Token(before.ActiveVersion(), id)
	if err != nil || len(token) != 43 {
		t.Fatalf("invalid token length or generation error: %v", err)
	}
	replayed, err := after.Token(1, id)
	if err != nil || replayed != token {
		t.Fatal("rotation changed an existing payment token")
	}
	rotated, err := after.Token(after.ActiveVersion(), id)
	if err != nil || rotated == token {
		t.Fatal("different keys must yield distinct tokens")
	}
	other, err := before.Token(1, otherID)
	if err != nil || other == token {
		t.Fatal("different payments must yield distinct tokens")
	}
	if _, err := after.Token(3, id); err == nil {
		t.Fatal("unknown key version succeeded")
	}
}

package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"

	"github.com/google/uuid"
)

// CheckoutTokens uses a dedicated keyring. Keep previous keys configured
// while their creation responses may still be replayed.
type CheckoutTokens struct {
	active int
	keys   map[int][32]byte
}

func NewCheckoutTokens(active int, keys map[int][32]byte) (CheckoutTokens, error) {
	if _, ok := keys[active]; !ok || active <= 0 {
		return CheckoutTokens{}, errors.New("checkout token active key is missing")
	}
	copied := make(map[int][32]byte, len(keys))
	for version, key := range keys {
		if version <= 0 || key == [32]byte{} {
			return CheckoutTokens{}, errors.New("invalid checkout token key")
		}
		copied[version] = key
	}
	return CheckoutTokens{active: active, keys: copied}, nil
}

func (c CheckoutTokens) ActiveVersion() int { return c.active }

// Token reconstructs the original credential for an authenticated merchant's
// idempotent response. Persist only its digest and the key version.
func (c CheckoutTokens) Token(version int, paymentID uuid.UUID) (string, error) {
	key, ok := c.keys[version]
	if !ok || paymentID == uuid.Nil {
		return "", errors.New("checkout token key or payment ID is unavailable")
	}
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte("paycore/checkout-token/v1\x00"))
	mac.Write(paymentID[:])
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// MatchesCheckoutToken compares a presented credential with its stored digest.
func MatchesCheckoutToken(digest []byte, token string) bool {
	actual := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(digest, actual[:]) == 1
}

// Package commissions implements the versioned tariff contract and fee arithmetic.
package commissions

import (
	"errors"
	"math"

	"github.com/google/uuid"

	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/pkg/money"
)

type Operation string

const (
	TransferP2P Operation = "TRANSFER_P2P"
	TransferOwn Operation = "TRANSFER_OWN"
	Payment     Operation = "PAYMENT"
)

var (
	ErrInvalidAmount = errors.New("commissions: amount must be positive and within the technical limit")
	ErrInvalidTariff = errors.New("commissions: invalid tariff")
	ErrNoTariff      = errors.New("commissions: no active tariff")
)

type Tariff struct {
	ID           uuid.UUID
	Operation    Operation
	Currency     money.Currency
	RateBP       int64
	FixedAmount  int64
	MinAmount    int64
	MaxAmount    int64
	RoundingMode string
}

// Fee applies HALF_UP to the proportional component, adds the fixed fee and
// clamps the result. Transfers between accounts of the same owner are free.
func (t Tariff) Fee(amount money.Money) (money.Money, error) {
	minor := amount.Amount()
	if minor <= 0 || minor > ledger.MaxAmount {
		return money.Money{}, ErrInvalidAmount
	}
	if amount.Currency() != t.Currency {
		return money.Money{}, money.ErrCurrencyMismatch
	}
	if (t.Operation != TransferP2P && t.Operation != TransferOwn && t.Operation != Payment) ||
		t.RoundingMode != "HALF_UP" || t.RateBP < 0 || t.RateBP > 10_000 ||
		t.FixedAmount < 0 || t.MinAmount < 0 || t.MaxAmount < t.MinAmount {
		return money.Money{}, ErrInvalidTariff
	}
	if t.Operation == TransferOwn {
		if t.RateBP != 0 || t.FixedAmount != 0 || t.MinAmount != 0 || t.MaxAmount != 0 {
			return money.Money{}, ErrInvalidTariff
		}
		return money.FromMinor(0, t.Currency)
	}

	const basisPoints = 10_000
	proportional := (minor*t.RateBP + basisPoints/2) / basisPoints
	// Saturation at the cap is equivalent to clamping the mathematical sum.
	// Avoid overflowing even if the configured fixed amount is near MaxInt64.
	if t.FixedAmount > math.MaxInt64-proportional {
		return money.FromMinor(t.MaxAmount, t.Currency)
	}
	return money.FromMinor(min(max(proportional+t.FixedAmount, t.MinAmount), t.MaxAmount), t.Currency)
}

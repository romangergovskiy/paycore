package commissions

import (
	"errors"
	"math"
	"testing"

	"pgregory.net/rapid"

	"github.com/romangergovskiy/paycore/internal/ledger"
	"github.com/romangergovskiy/paycore/pkg/money"
)

func TestFee(t *testing.T) {
	for _, tc := range []struct {
		name      string
		operation Operation
		amount    int64
		rate      int64
		fixed     int64
		minimum   int64
		maximum   int64
		want      int64
	}{
		{"minimum", TransferP2P, 100_000, 50, 0, 1_000, 50_000, 1_000},
		{"payment", Payment, 500_000, 150, 0, 1_000, 50_000, 7_500},
		{"cap", TransferP2P, 30_000_000, 50, 0, 0, 50_000, 50_000},
		{"half rounds up", TransferP2P, 100, 50, 0, 0, 50_000, 1},
		{"below half", Payment, 33, 150, 0, 0, 50_000, 0},
		{"fixed component", Payment, 333, 150, 7, 0, 50_000, 12},
		{"own accounts", TransferOwn, 500_000, 0, 0, 0, 0, 0},
		{"maximum amount and rate", Payment, ledger.MaxAmount, 10_000, 0, 0, math.MaxInt64, ledger.MaxAmount},
		{"fixed amount cannot overflow", Payment, ledger.MaxAmount, 10_000, math.MaxInt64, 0, 50_000, 50_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			amount, _ := money.FromMinor(tc.amount, money.RUB)
			tariff := Tariff{Operation: tc.operation, Currency: money.RUB, RateBP: tc.rate,
				FixedAmount: tc.fixed, MinAmount: tc.minimum, MaxAmount: tc.maximum, RoundingMode: "HALF_UP"}
			fee, err := tariff.Fee(amount)
			if err != nil || fee.Amount() != tc.want || fee.Currency() != money.RUB {
				t.Fatalf("Fee = %v, %v; want %d RUB minor units", fee, err, tc.want)
			}
		})
	}
}

func TestFeeRejectsInvalidInput(t *testing.T) {
	valid := Tariff{Operation: Payment, Currency: money.RUB, RateBP: 150, MaxAmount: 50_000, RoundingMode: "HALF_UP"}
	wrongCurrency, _ := money.FromMinor(500, "USD")
	zero, _ := money.FromMinor(0, money.RUB)
	positive, _ := money.FromMinor(500, money.RUB)
	if _, err := valid.Fee(wrongCurrency); !errors.Is(err, money.ErrCurrencyMismatch) {
		t.Fatal(err)
	}
	if _, err := valid.Fee(zero); !errors.Is(err, ErrInvalidAmount) {
		t.Fatal(err)
	}
	valid.MinAmount = valid.MaxAmount + 1
	if _, err := valid.Fee(positive); !errors.Is(err, ErrInvalidTariff) {
		t.Fatal(err)
	}
}

func TestFeeBoundsAndMonotonicity(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		lower := rapid.Int64Range(1, ledger.MaxAmount).Draw(t, "lower")
		upper := rapid.Int64Range(lower, ledger.MaxAmount).Draw(t, "upper")
		minimum := rapid.Int64Range(0, math.MaxInt64).Draw(t, "minimum")
		maximum := rapid.Int64Range(minimum, math.MaxInt64).Draw(t, "maximum")
		tariff := Tariff{
			Operation: Payment, Currency: money.RUB, RoundingMode: "HALF_UP",
			MinAmount: minimum, MaxAmount: maximum,
			RateBP:      rapid.Int64Range(0, 10_000).Draw(t, "rate"),
			FixedAmount: rapid.Int64Range(0, math.MaxInt64).Draw(t, "fixed"),
		}
		a, _ := money.FromMinor(lower, money.RUB)
		b, _ := money.FromMinor(upper, money.RUB)
		x, firstErr := tariff.Fee(a)
		y, secondErr := tariff.Fee(b)
		if firstErr != nil || secondErr != nil || x.Amount() < minimum || x.Amount() > y.Amount() || y.Amount() > maximum {
			t.Fatalf("invalid fee interval: min=%d, first=%d (%v), second=%d (%v), cap=%d", minimum, x.Amount(), firstErr, y.Amount(), secondErr, maximum)
		}
	})
}

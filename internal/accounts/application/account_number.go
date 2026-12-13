package application

import (
	"crypto/rand"
	"fmt"
	"math/big"
)

// NewAccountNumber generates the public synthetic account number defined by
// Q-13a: PC + 16 random decimal digits + a Luhn check digit.
func NewAccountNumber() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(10_000_000_000_000_000))
	if err != nil {
		return "", err
	}
	return FormatAccountNumber(n.Int64()), nil
}

// FormatAccountNumber formats a non-negative 16-digit payload with the Q-13a
// Luhn check digit. The caller must pass a value in [0, 10^16).
func FormatAccountNumber(n int64) string {
	digits := fmt.Sprintf("%016d", n)
	sum := 0
	for i := 0; i < len(digits); i++ {
		digit := int(digits[i] - '0')
		if i%2 == 1 {
			digit *= 2
			if digit > 9 {
				digit -= 9
			}
		}
		sum += digit
	}
	return fmt.Sprintf("PC%s%d", digits, (10-sum%10)%10)
}

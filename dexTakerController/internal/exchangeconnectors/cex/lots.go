package cex

import (
	"math"

	"github.com/shopspring/decimal"
)

// Satoshi is the lot size assumed when a venue reports none.
const Satoshi = 1e-8

// lots splits value into whole steps and a remainder in decimal arithmetic.
// Digits beyond the 12th decimal are float64 noise and are dropped first.
func lots(value, step float64) (count, rest, size decimal.Decimal) {
	size = decimal.NewFromFloat(step)
	count, rest = decimal.NewFromFloat(value).Round(12).QuoRem(size, 0)
	return count, rest, size
}

func validLots(value, step float64) bool {
	return value > 0 && step > 0 && !math.IsInf(value, 0) && !math.IsInf(step, 0)
}

// RoundUpToStep returns the smallest positive multiple of step that is not
// below value, or NaN when either is not a positive finite number.
func RoundUpToStep(value, step float64) float64 {
	if !validLots(value, step) {
		return math.NaN()
	}
	count, rest, size := lots(value, step)
	if rest.IsPositive() || count.IsZero() {
		count = count.Add(decimal.NewFromInt(1))
	}
	return count.Mul(size).InexactFloat64()
}

// RoundDownToStep returns the largest multiple of step that is not above
// value. It is zero below one step and for anything that is not a positive
// finite number.
func RoundDownToStep(value, step float64) float64 {
	if !validLots(value, step) {
		return 0
	}
	count, _, size := lots(value, step)
	return count.Mul(size).InexactFloat64()
}

// IsWholeSteps reports whether value is a positive multiple of step.
func IsWholeSteps(value, step float64) bool {
	if !validLots(value, step) {
		return false
	}
	count, rest, _ := lots(value, step)
	return rest.IsZero() && count.IsPositive()
}

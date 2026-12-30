package cex

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestRoundToStep(t *testing.T) {
	a, b := 0.1, 0.2 // variables, so the sum carries float64 noise
	for _, tc := range []struct{ value, step, down, up float64 }{
		{0.00123456, 0.00001, 0.00123, 0.00124},
		{0.003, 0.001, 0.003, 0.003},
		{a + b, 0.1, 0.3, 0.3},
		{0.0004, 0.001, 0, 0.001},
		{65987.659, 0.01, 65987.65, 65987.66},
		{65985.67, 0.1, 65985.6, 65985.7},
		{0.29, 0.01, 0.29, 0.29},
		{1e-9, Satoshi, 0, Satoshi},
	} {
		if got := RoundDownToStep(tc.value, tc.step); got != tc.down {
			t.Errorf("RoundDownToStep(%v, %v) = %v, want %v", tc.value, tc.step, got, tc.down)
		}
		if got := RoundUpToStep(tc.value, tc.step); got != tc.up {
			t.Errorf("RoundUpToStep(%v, %v) = %v, want %v", tc.value, tc.step, got, tc.up)
		}
		if got, want := IsWholeSteps(tc.value, tc.step), tc.down == tc.up; got != want {
			t.Errorf("IsWholeSteps(%v, %v) = %t, want %t", tc.value, tc.step, got, want)
		}
	}
}

func TestRoundToStepRejectsUnusableNumbers(t *testing.T) {
	for _, tc := range [][2]float64{
		{math.NaN(), 0.1}, {math.Inf(1), 0.1}, {-1, 0.1}, {0, 0.1}, {1, 0}, {1, -1}, {1, math.NaN()}, {1, math.Inf(1)},
	} {
		if up := RoundUpToStep(tc[0], tc[1]); !math.IsNaN(up) {
			t.Errorf("RoundUpToStep(%v) = %v, want NaN", tc, up)
		}
		if down := RoundDownToStep(tc[0], tc[1]); down != 0 {
			t.Errorf("RoundDownToStep(%v) = %v, want 0", tc, down)
		}
		if IsWholeSteps(tc[0], tc[1]) {
			t.Errorf("IsWholeSteps(%v) = true", tc)
		}
	}
}

// Every size a venue can quote must survive both roundings unchanged.
func TestRoundToStepKeepsWholeLots(t *testing.T) {
	for _, digits := range []int{0, 1, 2, 3, 4, 5, 8} {
		step, scale := math.Pow10(-digits), math.Pow10(digits)
		for range 2000 {
			lot := float64(rand.IntN(1_000_000)+1) / scale
			if RoundDownToStep(lot, step) != lot || RoundUpToStep(lot, step) != lot || !IsWholeSteps(lot, step) {
				t.Fatalf("lot %v with step %v changed: down %v, up %v", lot, step, RoundDownToStep(lot, step), RoundUpToStep(lot, step))
			}
		}
	}
}

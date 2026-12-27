package robosats

import (
	"testing"
	"time"
)

func TestReadinessSpentBond(t *testing.T) {
	for _, tc := range []struct {
		name, status         string
		attempted, submitted bool
		sends                int
	}{
		{"previously held", "IN_FLIGHT", true, true, 0},
		{"settled on send", "requested", false, false, 1},
		{"interrupted", "requested", true, false, 0},
		{"saved settlement", "SUCCEEDED", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &fakeWallet{status: map[string]string{"bond-hash": "SUCCEEDED"}}
			c := &Coordinator{Wallet: w, Store: &memoryStore{}}
			s := &Session{Request: TakeRequest{RequestID: 1, OrderID: "42"}, Payments: map[string]*Payment{
				"bond":   {Purpose: "bond", Hash: "bond-hash", Attempted: tc.attempted, Submitted: tc.submitted, Status: tc.status},
				"escrow": {Purpose: "escrow", Hash: "escrow-hash", Invoice: "lnbc1escrow", Status: "requested", ExpiresAt: time.Now().Add(time.Hour)},
			}}
			err := c.submitPending(t.Context(), s)
			if err == nil || s.Phase != PhaseNeedsReview || len(w.holds) != tc.sends || (tc.sends == 1 && w.holds[0] != ":bond-hash") {
				t.Fatalf("sent %v after bond settled, phase=%s err=%v", w.holds, s.Phase, err)
			}
		})
	}
}

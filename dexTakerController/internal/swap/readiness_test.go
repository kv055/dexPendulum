package swap

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestReadinessSwapFee(t *testing.T) {
	q := Quote{LightningOutputSat: 100000, LockupAmountSat: 100300, MinerFeeSat: 100, ServiceFeeSat: 200, FundingSatPerVByte: 10, FundingTxFeeSat: 10 * LockupTxVBytes}
	for _, tc := range []struct {
		name            string
		fee             uint64
		publishErr      error
		calls, releases int
	}{{"over budget", 3000, nil, 0, 1}, {"within budget", 1800, nil, 1, 0}, {"ambiguous broadcast", 1900, errors.New("timeout"), 1, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			w := &fakeWallet{fee: tc.fee, publishErr: tc.publishErr}
			store := &fakeStore{}
			c := Coordinator{Provider: &fakeProvider{quote: &q}, Wallet: w, Store: store, Sealer: fakeSealer{}, MaxFeeSat: 2500, MaxFeePPM: 25000, PollInterval: time.Millisecond}
			r, err := c.Execute(t.Context(), "r1", 1, 100000, 100000, 0, 100000, 200000)
			if w.calls != tc.calls || w.released != tc.releases || w.cap != 2200 {
				t.Fatalf("wallet=%+v err=%v", w, err)
			}
			if tc.calls == 0 {
				if err == nil || store.reserved || len(store.rows) != 0 {
					t.Fatal("over-budget lockup admitted")
				}
				return
			}
			if r.MinerFeeSat != 100+int64(tc.fee) || r.LockupTxID != "tx-1" || !store.reserved {
				t.Fatalf("incorrect funding receipt %+v", r)
			}
			if tc.publishErr != nil {
				if !errors.Is(err, tc.publishErr) || store.rows[r.ID].State != StateNeedsReview {
					t.Fatal("ambiguous funding was not parked")
				}
			} else if err != nil || r.State != StateSettled {
				t.Fatalf("settlement: %v", err)
			}
		})
	}
}

func TestSwapFeeOverflowRejected(t *testing.T) {
	for _, fee := range []int64{math.MaxInt64, 1 << 45} {
		q := Quote{LightningOutputSat: 1000, LockupAmountSat: 1010, ServiceFeeSat: 10, FundingTxFeeSat: fee, ExpiresAt: time.Now().Add(time.Minute)}
		if q.Validate(time.Now(), math.MaxInt64, 50000) == nil {
			t.Fatal("overflow bypassed fee ceiling")
		}
	}
}

func TestRefreshCannotIncreaseSwapBudget(t *testing.T) {
	p, w, s := &fakeProvider{}, &fakeWallet{}, &fakeStore{}
	c := Coordinator{Provider: p, Wallet: w, Store: s, Sealer: fakeSealer{}, MaxFeeSat: 100, MaxFeePPM: 50000}
	_, err := c.ExecuteWithinBudget(t.Context(), "trade-2", 2, 1000, 2000, 1000, 2000, 2000, 1039)
	if err == nil || p.creates != 0 || w.calls != 0 || s.reserved {
		t.Fatalf("quote above original budget progressed: %v", err)
	}
}

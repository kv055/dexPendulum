package cexaccount

import (
	"context"
	"strings"
	"testing"

	"dexTakerController/internal/db"
)

func TestCloseHedgeRejectsInvalidRequests(t *testing.T) {
	t.Setenv("MAX_HEDGE_BTC", "1.0")
	svc := NewService(credentialRepo{keysByProvider: map[string][]db.APIKey{}}, Config{})
	cases := []struct {
		name        string
		venue       string
		side        string
		btcNotional float64
		want        string
	}{
		{name: "unsupported venue", venue: "bybit_futures", side: "long", btcNotional: 0.01, want: "unsupported hedge venue"},
		{name: "bad side", venue: "binance_futures", side: "sideways", btcNotional: 0.01, want: "side must be"},
		{name: "zero notional", venue: "binance_futures", side: "long", btcNotional: 0, want: "btc_notional must be greater than zero"},
		// Reduce-only close must not be blocked by MAX_HEDGE_BTC: lowering a risk
		// cap must never strand an already-open short. It should proceed to key lookup.
		{name: "over open cap proceeds to key lookup", venue: "binance_futures", side: "long", btcNotional: 5, want: "no active API keys"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.CloseHedge(context.Background(), tc.venue, tc.side, tc.btcNotional, "tf-1-c1")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCloseHedgeRequiresFuturesCredentials(t *testing.T) {
	t.Setenv("MAX_HEDGE_BTC", "1.0")
	svc := NewService(credentialRepo{keysByProvider: map[string][]db.APIKey{}}, Config{})
	_, err := svc.CloseHedge(context.Background(), "kraken_futures", "long", 0.01, "tf-1-c1")
	if err == nil || !strings.Contains(err.Error(), "no active API keys") {
		t.Fatalf("err = %v, want missing-credentials error", err)
	}
}

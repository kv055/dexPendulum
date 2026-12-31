package tradeflow_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/tradeflow"
)

// The DEX ended the trade after its hedge was closed, and the BTC came back. It gets one
// new hedge with the same rules as the first one, whatever the DEX and the exchange.
// TestEndedSale in healthcheck checks when this happens.
func TestReturnedBTC(t *testing.T) {
	type want struct {
		done   bool    // the operator has to do the rest
		hedges int     // hedge orders that reached the exchange
		open   float64 // new hedge recorded on the trade
		alerts []string
	}
	hedged := want{done: true, hedges: 1, open: .01, alerts: []string{"your turn: btc came back and is hedged again"}}
	unknown := want{hedges: 1, alerts: []string{"checking automatically: hedge result unknown"}}
	replies := func(r ...hedgeReply) func(*simExchange) {
		return func(x *simExchange) { x.replies = r }
	}
	cases := []struct {
		name   string
		setup  func(*simExchange)
		crash  crashPoint
		waits  time.Duration
		later  func(*simExchange)
		want   want
		kraken *want
	}{
		{name: "opens", want: hedged},
		{name: "filled partly", setup: replies(fillsPartly), want: want{done: true, hedges: 1, open: .004, alerts: []string{"only partly hedged"}}},
		{name: "refused once", setup: replies(refuses, fills), want: want{done: true, hedges: 2, open: .01, alerts: hedged.alerts}},
		{name: "refused always", setup: replies(refuses), want: want{done: true, hedges: 3, alerts: []string{"your turn: btc is not hedged"}}},
		{name: "reply lost, order filled", setup: replies(fillsNoReply), want: hedged},
		{name: "order lost", setup: replies(losesOrder), want: unknown},
		{name: "order lost for 30 minutes", setup: replies(losesOrder), waits: 31 * time.Minute,
			want: want{done: true, hedges: 1, alerts: []string{"checking automatically", "your turn: hedge result unknown"}}},
		{name: "account holds another position", setup: func(x *simExchange) { x.position = .005 },
			want: want{done: true, alerts: []string{"already holds a short position"}}},
		{name: "account cannot be read at first", setup: func(x *simExchange) { x.positionFaults = 1 << 20 }, later: func(x *simExchange) { x.positionFaults = 0 },
			want: want{done: true, hedges: 1, open: .01, alerts: []string{"checking automatically: btc is not hedged yet", "hedged again"}}},
		{name: "restart before the order is noted", crash: beforeAttempt, want: hedged},
		{name: "restart before the order is sent", crash: beforeSend, want: want{alerts: unknown.alerts}},
		{name: "restart after the order was sent", crash: afterSend, want: hedged, kraken: &unknown},
	}

	base := tradeflow.ExchangeTestOrder(t)
	keys := newSimKeys(t)
	for _, tc := range cases {
		for _, dex := range dexFlows {
			for _, exchange := range exchanges {
				t.Run(fmt.Sprintf("%s/%s/%s", tc.name, dex.name, exchange), func(t *testing.T) {
					x, svc, a, run := newTrade(t, base, keys, dex, exchange)
					run.first(t.Context())
					for range 4 {
						run.next(t.Context())
					}
					if x.sent != 1 || x.transfersSent != 1 {
						t.Fatalf("the trade did not reach the DEX: %q", a.sent)
					}

					// The offer was taken and the hedge closed.
					x.set(func() {
						x.timePasses()
						x.position, x.sent, a.sent = 0, 0, nil
						if tc.setup != nil {
							tc.setup(x)
						}
					})
					taken := run.store.Row(t)
					taken.SetStatus(db.StatusDexPositionTaken, "")
					taken.CexToDexWithdrawalTxDetails = json.RawMessage(`{"payment_hash":"escrow","amount_sat":1000000}`)
					svc.crash = tc.crash

					saved := func() *db.RefundHedge {
						meta, err := db.ParseDexOfferCreation(run.store.Row(t).DexOfferCreation)
						if err != nil {
							t.Fatal(err)
						}
						return meta.RefundHedge
					}
					check := func(ctx context.Context) {
						row, err := run.store.GetTransaction(1)
						if err != nil {
							t.Fatal(err)
						}
						if err := run.tf.HedgeReturnedBTC(ctx, row, "proof"); err != nil {
							t.Error(err)
						}
						run.next(ctx) // The worker that owned the trade must leave it alone.
					}
					if crashed := runUntilCrash(t.Context(), check); crashed != (tc.crash != "") {
						t.Fatalf("simulated crash happened=%t: %q", crashed, a.sent)
					}
					x.set(x.timePasses)
					if tc.waits > 0 {
						run.store.Age(t, tc.waits)
					}
					for i := range 6 {
						if i == 3 && tc.later != nil {
							x.set(func() { tc.later(x) })
						}
						if row := run.store.Row(t); row.Status != db.StatusTransactionNeedsReview {
							t.Fatalf("another worker could go on with the trade: %s", row.Status)
						}
						check(t.Context())
					}

					w := tc.want
					if exchange == "kraken" && tc.kraken != nil {
						w = *tc.kraken
					}
					hedge := saved()
					if hedge == nil || hedge.Done != w.done || !same(hedge.OpenBTC, w.open) || !same(hedge.SizeBTC, .01) || hedge.Proof != "proof" {
						t.Errorf("saved hedge %+v, want done=%v open=%.4f", hedge, w.done, w.open)
					}
					if dex.name == "robosats" && run.store.JobState() != "needs_review" {
						t.Errorf("the operator cannot close the trade: the RoboSats job is still %s", run.store.JobState())
					}
					if x.sent != w.hedges || x.transfersSent != 1 {
						t.Errorf("%d hedge orders and %d transfers reached the exchange, want %d and 1", x.sent, x.transfersSent, w.hedges)
					}
					if told := strings.ToLower(strings.Join(a.sent, "\n")); len(a.sent) != len(w.alerts) {
						t.Errorf("alerts %q, want %q", a.sent, w.alerts)
					} else {
						for _, text := range w.alerts {
							if !strings.Contains(told, text) {
								t.Errorf("the operator is not told %q: %q", text, a.sent)
							}
						}
					}
				})
			}
		}
	}
}

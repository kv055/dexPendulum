package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"commons/peach"
	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/mostro"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

// docs/exchange-rules.md has the rule for a trade that the DEX ends early. It is the
// same for every DEX and every exchange. TestReturnedBTC in tradeflow checks how the
// new hedge itself is opened.

// saleState is what the DEX reports.
type saleState string

const (
	running     saleState = "running"
	cancelled   saleState = "cancelled"
	disputed    saleState = "in dispute"
	unreachable saleState = "unreachable"
)

const tradeSats = 1_000_000 // 0.01 BTC

// saleRig is one trade whose offer was taken.
type saleRig struct {
	h         *HealthChecker
	tx        *db.Transaction
	wallet    *fakeWallet
	exchange  *accountAwareFakeHedge
	alerts    *fakeAnomalyNotifier
	newHedges func() int
	dex       func(saleState)
	back      func(sats int64) // how much BTC came back; 0 means nothing yet
}

func (r *saleRig) check(times int) {
	for range times {
		_ = r.h.verify(context.Background(), r.tx)
	}
}

// withoutHedge makes this a trade that was paid from our own wallet.
func (r *saleRig) withoutHedge(refill string) {
	r.tx.TradeMode, r.tx.CexCounterPositionOpenDetails, r.tx.BTCPoolRefillStatus = "hedgeless_double_collateral", nil, refill
	r.tx.CexBitcoinAmount = float64(tradeSats) / 1e8
}

func (r *saleRig) closeHedge(t *testing.T) {
	t.Helper()
	leg, err := hedgeOpenLegOf(r.tx)
	if err != nil {
		t.Fatal(err)
	}
	r.exchange.liveSnap = &cexaccount.HedgeSnapshot{Side: "flat"}
	r.h.recordCloseProof(r.tx, leg, .01, "order_fills", r.exchange.liveSnap)
}

var hedgeInstruments = map[string]string{"binance": "BTCUSDT", "kraken": "PF_XBTUSD", "coinbase": "BTC-PERP"}

func newSaleRig(t *testing.T, dex db.DexPlatform, exchange string) *saleRig {
	t.Helper()
	venue := &accountAwareFakeHedge{liveSnap: &cexaccount.HedgeSnapshot{Side: "short", SizeBTC: .01}}
	wallet, recoverer, bisq2State := &fakeWallet{}, &fakeRecoverer{}, ""
	r := &saleRig{exchange: venue, wallet: wallet, alerts: &fakeAnomalyNotifier{enabled: true}}
	r.newHedges = func() int { return recoverer.newHedges }
	r.h = &HealthChecker{repo: &fakeTransactionStore{}, reviews: &fakeReviewFlagger{}, anomaly: r.alerts, hedge: venue, recoverer: recoverer,
		Wallet: func() WalletSource { return wallet }}
	execution := map[string]any{"exchange": string(dex)}
	relay := db.CexToDexRelayDetails{AmountSat: tradeSats, TxID: "deposit", PaymentMethod: "onchain"}
	meta := db.DexOfferMeta{SelectedOffer: json.RawMessage(`{"quote_id":"q"}`)}

	switch dex {
	case db.DexBisq:
		execution["trade_id"], execution["deposit_tx_id"] = "t1", "deposit"
		meta.BisqExecution = &db.BisqExecutionPlan{TradeAmountSats: tradeSats, SecurityDepositSats: 100_000}
		source := &fakeBisqPositionSource{}
		daemon, chain := &refundBisq{fakeBisqPositionSource: source}, &refundChain{fakeBitcoinTransactionSource: &fakeBitcoinTransactionSource{}}
		r.h.bisq, r.h.btc = daemon, chain
		trade := bisq.Trade{TradeID: "t1", DepositTxID: "deposit", TradeAmountSats: tradeSats, ContractAsJSON: `{"takerPayoutAddressString":"ours"}`}
		r.dex = func(s saleState) {
			next := trade
			next.HasFailed = s == cancelled
			if s == disputed {
				next.DisputeState = "MEDIATION_REQUESTED"
			}
			source.trade, source.err = &next, dexError(s)
		}
		r.back = func(sats int64) {
			trade.PayoutTxID = ""
			if daemon.balance = sats; sats > 0 {
				trade.PayoutTxID = "payout"
				chain.proof = &bitcoin.FundingProof{TxID: "payout", Address: "ours", AmountSats: uint64(sats), Confirmations: 1}
			}
			source.trade.PayoutTxID = trade.PayoutTxID
		}
	case db.DexRoboSats:
		execution["position_id"], execution["coordinator_id"], execution["payment_hash"] = "123", "lake", "escrow"
		relay = db.CexToDexRelayDetails{AmountSat: tradeSats, PaymentHash: "escrow", PaymentMethod: "lightning"}
		orders := &fakeRoboSatsOrders{}
		r.h.robosats = orders
		r.dex = func(s saleState) {
			status := map[saleState]int{running: robosats.StatusSendingFiat, cancelled: robosats.StatusCollaborativeCancel, disputed: robosats.StatusInDispute}[s]
			orders.pos, orders.err = &robosats.Position{ID: "123", IsSeller: true, IsTaker: true, EscrowLocked: s == running, Status: status}, dexError(s)
		}
		r.back = wallet.lightning
	case db.DexHodlHodl:
		execution["contract_id"] = "c1"
		source := &fakeHodlPositionSource{}
		r.h.hodlhodl = source
		r.dex = func(s saleState) {
			status := map[saleState]hodlhodl.ContractStatus{running: hodlhodl.ContractInProgress, cancelled: hodlhodl.ContractCanceled, disputed: hodlhodl.ContractDisputed}[s]
			source.contract, source.err = &hodlhodl.Contract{ID: "c1", Status: status}, dexError(s)
		}
		r.back = wallet.onchain
	case db.DexPeachBitcoin:
		execution["contract_id"] = "c1"
		source := &fakePeach{}
		r.h.peach = source
		r.dex = func(s saleState) {
			source.contract, source.err = &peach.Contract{ID: "c1", TradeStatus: "paymentRequired"}, dexError(s)
			switch s {
			case cancelled:
				source.contract.Canceled, source.contract.TradeStatus = true, "tradeCanceled"
			case disputed:
				source.contract.DisputeActive, source.contract.TradeStatus = true, "dispute"
			}
		}
		r.back = wallet.onchain
	case db.DexMostro:
		execution["mostro_trade_ref"], execution["payment_hash"] = "node:order:42", "escrow"
		relay = db.CexToDexRelayDetails{AmountSat: tradeSats, PaymentHash: "escrow", PaymentMethod: "lightning"}
		node := &fakeMostroReconciler{}
		r.h.mostro = node
		r.dex = func(s saleState) {
			switch node.err = dexError(s); s {
			case cancelled:
				node.err = fmt.Errorf("%w: node reported canceled", mostro.ErrNeedsReview)
			case disputed:
				node.err = fmt.Errorf("%w: node reported dispute-initiated-by-peer", mostro.ErrNeedsReview)
			}
		}
		r.back = wallet.lightning
	case db.DexBisq2:
		execution["trade_id"] = "c1"
		meta.ResolvedRoute = &db.ResolvedRoute{BTCAmount: .01}
		relay = db.CexToDexRelayDetails{}
		r.h.BisqEasyState = func(context.Context, string) (string, bool, error) {
			return bisq2State, bisq2State == "PEER_CANCELLED", nil
		}
		r.dex = func(s saleState) {
			bisq2State = map[saleState]string{running: "TAKER_RECEIVED_TAKE_OFFER_RESPONSE", cancelled: "PEER_CANCELLED"}[s]
		}
		// The BTC stays in our wallet until the buyer is paid.
		r.back = func(sats int64) {
			delete(execution, "relay_intent")
			if sats == 0 {
				execution["relay_intent"] = map[string]any{"amount_sat": tradeSats}
			}
			meta.Execution = execution
			r.tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
		}
	}

	meta.Execution = execution
	raw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		t.Fatal(err)
	}
	r.tx = hedgeReleaseTx(t, dex, nil)
	r.tx.Status, r.tx.DexOfferCreation = db.StatusDexPositionTaken, raw
	r.tx.Cex, r.tx.CexHedgingPosition = db.CexExchange(exchange), db.CexExchange(exchange)
	r.tx.CexCounterPositionOpenDetails, _ = json.Marshal(cexaccount.HedgeOpenResult{Venue: exchange + "_futures", Instrument: hedgeInstruments[exchange],
		Side: "short", BTCNotional: .01, Account: &db.HedgeAccountIdentity{APIKeyID: 42}})
	if dex != db.DexBisq2 {
		r.tx.CexToDexWithdrawalTxDetails, _ = json.Marshal(relay)
	}
	r.dex(running)
	r.back(0)
	return r
}

func dexError(s saleState) error {
	if s == unreachable {
		return errors.New("connection refused")
	}
	return nil
}

// fakeWallet is our own wallet. Both kinds of return belong to the trade's own payment.
type fakeWallet struct {
	refund  int64
	payment string
}

func (w *fakeWallet) onchain(sats int64) { w.refund = sats }

func (w *fakeWallet) lightning(sats int64) {
	if w.payment = "IN_FLIGHT"; sats > 0 {
		w.payment = "FAILED"
	}
}

func (w *fakeWallet) FindRefund(_ context.Context, deposit string) (string, int64, error) {
	if deposit != "deposit" || w.refund == 0 {
		return "", 0, nil
	}
	return "refund", w.refund, nil
}

func (w *fakeWallet) LookupLightningPayment(_ context.Context, hash string) (string, bool, error) {
	if hash != "escrow" {
		return "", false, nil
	}
	return w.payment, true, nil
}

type refundBisq struct {
	*fakeBisqPositionSource
	balance int64
}

func (b *refundBisq) FundingAddressConfirmedSats(context.Context, string) (int64, error) {
	return b.balance, nil
}

type refundChain struct {
	*fakeBitcoinTransactionSource
	proof *bitcoin.FundingProof
}

func (c *refundChain) ProveRefund(_ context.Context, id, addr string, minimum uint64, deposit string) (*bitcoin.FundingProof, error) {
	if id != "payout" || addr != "ours" || minimum != tradeSats || deposit != "deposit" {
		return nil, errors.New("wrong escrow")
	}
	return c.proof, nil
}

type fakePeach struct {
	contract *peach.Contract
	err      error
}

func (p *fakePeach) GetContract(context.Context, string) (*peach.Contract, error) {
	return p.contract, p.err
}

type saleWant struct {
	closes, newHedges, alerts int
	parked                    bool // the program is done with the trade and the operator settles it
}

func TestEndedSale(t *testing.T) {
	onchain := []db.DexPlatform{db.DexBisq, db.DexHodlHodl, db.DexPeachBitcoin}
	all := append([]db.DexPlatform{db.DexRoboSats, db.DexMostro, db.DexBisq2}, onchain...)
	noBisq2 := append([]db.DexPlatform{db.DexRoboSats, db.DexMostro}, onchain...)

	cases := []struct {
		name  string
		dexes []db.DexPlatform
		run   func(*testing.T, *saleRig)
		want  saleWant
	}{
		{"running: hedge is closed", all, func(_ *testing.T, r *saleRig) { r.check(4) }, saleWant{closes: 1}},
		{"cancelled, hedge open, BTC not back", all, func(_ *testing.T, r *saleRig) { r.dex(cancelled); r.check(4) }, saleWant{alerts: 1}},
		{"cancelled, hedge open, BTC back", all, func(_ *testing.T, r *saleRig) {
			r.dex(cancelled)
			r.back(tradeSats)
			r.check(4)
		}, saleWant{alerts: 1, parked: true}},
		{"cancelled, hedge closed, BTC back", all, func(t *testing.T, r *saleRig) {
			r.closeHedge(t)
			r.dex(cancelled)
			r.back(tradeSats)
			r.check(4)
		}, saleWant{newHedges: 1, parked: true}},
		{"cancelled, hedge closed, BTC not back", all, func(t *testing.T, r *saleRig) {
			r.closeHedge(t)
			r.dex(cancelled)
			r.check(4)
		}, saleWant{alerts: 1}},
		{"cancelled, hedge closed, BTC back later", all, func(t *testing.T, r *saleRig) {
			r.closeHedge(t)
			r.dex(cancelled)
			r.check(2)
			r.back(tradeSats)
			r.check(2)
		}, saleWant{newHedges: 1, alerts: 1, parked: true}},
		{"cancelled, only half of the BTC back", onchain, func(t *testing.T, r *saleRig) {
			r.closeHedge(t)
			r.dex(cancelled)
			r.back(tradeSats / 2)
			r.check(4)
		}, saleWant{alerts: 1}},
		{"in dispute, hedge closed", noBisq2, func(t *testing.T, r *saleRig) {
			r.closeHedge(t)
			r.dex(disputed)
			r.check(4)
		}, saleWant{alerts: 1}},
		{"in dispute, hedge open", noBisq2, func(_ *testing.T, r *saleRig) { r.dex(disputed); r.check(4) }, saleWant{alerts: 1}},
		{"cancelled after the buyer's payment arrived", all, func(t *testing.T, r *saleRig) {
			r.closeHedge(t)
			r.tx.Status, r.tx.DexFiatArrival = db.StatusDexFiatHasArrived, json.RawMessage(`{"source":"manual"}`)
			r.dex(cancelled)
			r.back(tradeSats)
			r.check(4)
		}, saleWant{alerts: 1}},
		{"cancelled while the hedge was being closed", all, func(t *testing.T, r *saleRig) {
			meta, err := db.ParseDexOfferCreation(r.tx.DexOfferCreation)
			if err != nil {
				t.Fatal(err)
			}
			meta.HedgeCloseAttempts = []db.HedgeAttemptMeta{{Attempt: 1, ClientOrderID: "tf-42-c1", At: time.Now().UTC().Format(time.RFC3339)}}
			r.tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
			r.exchange.orderFilled, r.exchange.orderSide, r.exchange.orderSizeBTC = true, "long", .01
			r.exchange.liveSnap = &cexaccount.HedgeSnapshot{Side: "flat"}
			r.dex(cancelled)
			if r.tx.Dex != db.DexBisq2 { // back rewrites the trade there, and nothing was paid out
				r.back(tradeSats)
			} else {
				dropRelayIntent(t, r.tx)
			}
			r.check(4)
		}, saleWant{newHedges: 1, parked: true}},
		{"cancelled, operator closed the hedge himself", all, func(_ *testing.T, r *saleRig) {
			r.dex(cancelled)
			r.check(2)
			r.exchange.liveSnap = &cexaccount.HedgeSnapshot{Side: "flat"}
			r.back(tradeSats)
			r.check(2)
		}, saleWant{alerts: 2, parked: true}},
		{"no hedge: cancelled, BTC not back", all, func(_ *testing.T, r *saleRig) {
			r.withoutHedge("restored")
			r.dex(cancelled)
			r.check(4)
		}, saleWant{alerts: 1}},
		{"no hedge: cancelled, BTC back", all, func(_ *testing.T, r *saleRig) {
			r.withoutHedge("awaiting_security_deposit")
			r.dex(cancelled)
			r.back(tradeSats)
			r.check(4)
		}, saleWant{alerts: 1, parked: true}},
		{"no hedge: cancelled, BTC back before the purchase", all, func(_ *testing.T, r *saleRig) {
			r.withoutHedge("needs_review")
			r.dex(cancelled)
			r.back(tradeSats)
			r.check(4)
		}, saleWant{alerts: 1, parked: true}},
		{"no hedge: cancelled, BTC back while the program still buys", all, func(_ *testing.T, r *saleRig) {
			r.withoutHedge("spot_bought")
			r.dex(cancelled)
			r.back(tradeSats)
			r.check(2)
			r.withoutHedge("restored")
			r.check(2)
		}, saleWant{alerts: 2, parked: true}},
		{"no hedge: cancelled after the buyer's payment arrived", all, func(_ *testing.T, r *saleRig) {
			r.withoutHedge("restored")
			r.tx.Status, r.tx.DexFiatArrival = db.StatusDexFiatHasArrived, json.RawMessage(`{"source":"manual"}`)
			r.dex(cancelled)
			r.back(tradeSats)
			r.check(4)
		}, saleWant{alerts: 1}},
		{"DEX unreachable: hedge is left alone", noBisq2, func(_ *testing.T, r *saleRig) { r.dex(unreachable); r.check(4) }, saleWant{}},
	}
	for _, tc := range cases {
		for _, dex := range tc.dexes {
			for exchange := range hedgeInstruments {
				t.Run(fmt.Sprintf("%s/%s/%s", tc.name, dex, exchange), func(t *testing.T) {
					r := newSaleRig(t, dex, exchange)
					tc.run(t, r)
					got := saleWant{closes: r.exchange.closeCalls, newHedges: r.newHedges(), alerts: len(r.alerts.calls), parked: db.ParkedForReview(r.tx)}
					want := tc.want
					if dex == db.DexMostro && tc.name == "DEX unreachable: hedge is left alone" {
						want.alerts = 1 // The node talks through relays, so a long silence is reported.
					}
					if got != want {
						t.Errorf("got %+v, want %+v; alerts: %+v", got, want, r.alerts.calls)
					}
				})
			}
		}
	}
}

// A refill buys only while the DEX says that the sale goes on.
func TestSaleProblem(t *testing.T) {
	for _, dex := range []db.DexPlatform{db.DexBisq, db.DexHodlHodl, db.DexPeachBitcoin, db.DexRoboSats} {
		for state, want := range map[saleState]struct{ problem, fails bool }{
			running: {}, cancelled: {problem: true}, disputed: {problem: true}, unreachable: {fails: true}} {
			t.Run(fmt.Sprintf("%s/%s", dex, state), func(t *testing.T) {
				r := newSaleRig(t, dex, "binance")
				r.withoutHedge("pending")
				r.dex(state)
				problem, err := r.h.SaleProblem(t.Context(), r.tx)
				if (problem != "") != want.problem || (err != nil) != want.fails || len(r.alerts.calls) != 0 {
					t.Errorf("problem=%q err=%v alerts=%v", problem, err, r.alerts.calls)
				}
				r.tx.Status, r.tx.DexFiatArrival = db.StatusDexFiatHasArrived, json.RawMessage(`{"source":"manual"}`)
				if problem, _ := r.h.SaleProblem(t.Context(), r.tx); problem != "" {
					t.Errorf("the buyer paid, but the sale ended: %s", problem)
				}
			})
		}
	}
	for _, dex := range []db.DexPlatform{db.DexBisq, db.DexRoboSats} {
		r := newSaleRig(t, dex, "binance")
		r.h.bisq, r.h.robosats = nil, nil
		if problem, err := r.h.SaleProblem(t.Context(), r.tx); problem != "" || err == nil {
			t.Errorf("%s is not connected, but the sale goes on: %q", dex, problem)
		}
	}
}

func dropRelayIntent(t *testing.T, tx *db.Transaction) {
	t.Helper()
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		t.Fatal(err)
	}
	delete(meta.Execution, "relay_intent")
	tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
}

// Everything that looks like returned BTC but is not.
func TestReturnedBTCNeedsProof(t *testing.T) {
	lightning, onchain := []db.DexPlatform{db.DexRoboSats, db.DexMostro}, []db.DexPlatform{db.DexHodlHodl, db.DexPeachBitcoin}
	payment := func(status string) func(*saleRig) {
		return func(r *saleRig) { r.wallet.payment = status }
	}
	relay := func(d db.CexToDexRelayDetails) func(*saleRig) {
		return func(r *saleRig) { r.tx.CexToDexWithdrawalTxDetails, _ = json.Marshal(d) }
	}
	disconnected := func(r *saleRig) { r.h.Wallet = func() WalletSource { return nil } }
	bisqTrade := func(change func(*bisq.Trade)) func(*saleRig) {
		return func(r *saleRig) { change(r.h.bisq.(*refundBisq).trade) }
	}
	for _, tc := range []struct {
		name  string
		dexes []db.DexPlatform
		spoil func(*saleRig)
	}{
		{"payment unknown", lightning, payment("NOT_FOUND")},
		{"payment still locked", lightning, payment("IN_FLIGHT")},
		{"payment settled", lightning, payment("SUCCEEDED")},
		{"another payment", lightning, relay(db.CexToDexRelayDetails{AmountSat: tradeSats, PaymentHash: "other"})},
		{"payment not saved", lightning, relay(db.CexToDexRelayDetails{AmountSat: tradeSats})},
		{"another deposit", onchain, relay(db.CexToDexRelayDetails{AmountSat: tradeSats, TxID: "other"})},
		{"deposit not saved", onchain, relay(db.CexToDexRelayDetails{AmountSat: tradeSats})},
		{"more than the mining fee missing", onchain, func(r *saleRig) { r.wallet.refund = tradeSats - refundFeeSats - 1 }},
		{"wallet not connected", append(lightning, onchain...), disconnected},
		{"no payout", []db.DexPlatform{db.DexBisq}, bisqTrade(func(b *bisq.Trade) { b.PayoutTxID = "" })},
		{"payout from another deposit", []db.DexPlatform{db.DexBisq}, bisqTrade(func(b *bisq.Trade) { b.DepositTxID = "other" })},
		{"payout address unknown", []db.DexPlatform{db.DexBisq}, bisqTrade(func(b *bisq.Trade) { b.ContractAsJSON = "{}" })},
		{"payout not confirmed", []db.DexPlatform{db.DexBisq}, func(r *saleRig) { r.h.btc.(*refundChain).proof.Confirmations = 0 }},
		{"payout not in the Bisq wallet", []db.DexPlatform{db.DexBisq}, func(r *saleRig) { r.h.bisq.(*refundBisq).balance = 0 }},
		{"payout already sent to the buyer", []db.DexPlatform{db.DexBisq}, bisqTrade(func(b *bisq.Trade) { b.IsPaymentReceivedMessageSent = true })},
	} {
		for _, dex := range tc.dexes {
			t.Run(tc.name+"/"+string(dex), func(t *testing.T) {
				r := newSaleRig(t, dex, "kraken")
				r.closeHedge(t)
				r.dex(cancelled)
				r.back(tradeSats)
				tc.spoil(r)
				r.check(3)
				if r.newHedges() != 0 || len(r.alerts.calls) != 1 || db.ParkedForReview(r.tx) {
					t.Fatalf("new hedges %d, parked %v, alerts %+v", r.newHedges(), db.ParkedForReview(r.tx), r.alerts.calls)
				}
			})
		}
	}
	t.Run("a mining fee is no loss", func(t *testing.T) {
		r := newSaleRig(t, db.DexHodlHodl, "kraken")
		r.closeHedge(t)
		r.dex(cancelled)
		r.back(tradeSats - refundFeeSats)
		if r.check(1); r.newHedges() != 1 {
			t.Fatalf("no new hedge: %+v", r.alerts.calls)
		}
	})
}

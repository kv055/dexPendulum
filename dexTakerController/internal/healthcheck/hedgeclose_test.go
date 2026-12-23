package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

// fakeHedgeCloser records close placements and replays scripted venue answers.
type fakeHedgeCloser struct {
	closes   []hedgeCloseCall
	closeIDs []string // order ids returned per placement, in order
	closeErr error

	orders   map[string]*cexaccount.HedgeOrderStatus // by client order id, then order id
	orderErr map[string]error

	live    *cexaccount.HedgeSnapshot
	liveSeq []*cexaccount.HedgeSnapshot // successive live reads when set
	liveErr error
}

type hedgeCloseCall struct {
	venue       string
	side        string
	sizeBTC     float64
	clientOrder string
}

func (f *fakeHedgeCloser) CloseHedge(_ context.Context, venue, side string, sizeBTC float64, clientOrderID string) (*cexaccount.HedgeCloseResult, error) {
	if f.closeErr != nil {
		return nil, f.closeErr
	}
	call := hedgeCloseCall{venue: venue, side: side, sizeBTC: sizeBTC, clientOrder: clientOrderID}
	f.closes = append(f.closes, call)
	orderID := "CLOSE-" + strings.ReplaceAll(clientOrderID, "tf-", "")
	if len(f.closeIDs) >= len(f.closes) {
		orderID = f.closeIDs[len(f.closes)-1]
	}
	return &cexaccount.HedgeCloseResult{
		Venue: venue, Side: side, BTCNotional: sizeBTC,
		OrderID: orderID, ClientOrderID: clientOrderID, Status: "new", ReduceOnly: true,
	}, nil
}

func (f *fakeHedgeCloser) QueryHedgeOrder(_ context.Context, _, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error) {
	for _, key := range []string{clientOrderID, orderID} {
		if err, ok := f.orderErr[key]; ok {
			return nil, err
		}
		if status, ok := f.orders[key]; ok {
			return status, nil
		}
	}
	return nil, errors.New("order not reported (ambiguous)")
}

func (f *fakeHedgeCloser) LiveHedgePosition(_ context.Context, _ string) (*cexaccount.HedgeSnapshot, error) {
	if f.liveErr != nil {
		return nil, f.liveErr
	}
	if len(f.liveSeq) > 0 {
		snap := f.liveSeq[0]
		if len(f.liveSeq) > 1 {
			f.liveSeq = f.liveSeq[1:]
		}
		return snap, nil
	}
	return f.live, nil
}

func filledCloseOrder(orderID, clientID string, filledBTC float64) *cexaccount.HedgeOrderStatus {
	return &cexaccount.HedgeOrderStatus{
		Venue: "binance_futures", OrderID: orderID, ClientOrderID: clientID,
		Side: "long", Status: "filled", FilledBTC: filledBTC,
	}
}

// fakeHedgeHodlSource replays a configurable HodlHodl completion flag.
type fakeHedgeHodlSource struct {
	completed bool
	err       error
}

func (f *fakeHedgeHodlSource) GetContract(_ context.Context, _ string) (*hodlhodl.Contract, error) {
	return &hodlhodl.Contract{Status: hodlhodl.ContractCompleted}, nil
}

func (f *fakeHedgeHodlSource) IsContractCompleted(_ context.Context, _ string) (bool, error) {
	return f.completed, f.err
}

// hedgeReleaseTx builds a released row carrying a recorded 0.01 BTC short on
// binance_futures — the hedge the settlement gate must unwind.
func hedgeReleaseTx(t *testing.T, dex db.DexPlatform, execution map[string]any) *db.Transaction {
	t.Helper()
	meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{Execution: execution})
	if err != nil {
		t.Fatal(err)
	}
	open, err := json.Marshal(map[string]any{
		"venue": "binance_futures", "instrument": "BTCUSDT",
		"side": "short", "btc_notional": 0.01,
		"order_id": "OPEN-1", "client_order_id": "tf-42-h1", "status": "filled",
	})
	if err != nil {
		t.Fatal(err)
	}
	return &db.Transaction{
		ID: 42, Direction: "bid", Dex: dex, Status: db.StatusDexPositionReleased,
		TradeMode: "hedgefull_single_collateral",
		Cex:       db.CexBinance, CexHedgingPosition: db.CexBinance,
		CexBitcoinAmount: 0.01, CexCounterPositionOpenDetails: open,
		DexOfferCreation: meta,
	}
}

func closeProof(t *testing.T, tx *db.Transaction) hedgeCloseDetails {
	t.Helper()
	var details hedgeCloseDetails
	if err := json.Unmarshal(tx.CexCounterPositionCloseDetails, &details); err != nil {
		t.Fatalf("close details are not parseable: %v (%s)", err, tx.CexCounterPositionCloseDetails)
	}
	return details
}

func TestHedgeCloseGateBlocksCompletionWithoutCloser(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexHodlHodl, map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"})
	h := &HealthChecker{repo: &fakeTransactionStore{}, hodlhodl: &fakeHedgeHodlSource{completed: true}}
	if err := h.verifyDexPositionReleased(context.Background(), tx); err == nil ||
		!strings.Contains(err.Error(), "hedge close is not configured") {
		t.Fatalf("err = %v, want missing-closer error", err)
	}
	if tx.TransactionComplete {
		t.Fatal("transaction completed with the futures short still open and no closer configured")
	}
}

func TestHedgeCloseCompletesEveryDexAfterVerifiedClose(t *testing.T) {
	build := func(t *testing.T, dex db.DexPlatform) (*db.Transaction, *HealthChecker, *fakeTransactionStore) {
		store := &fakeTransactionStore{}
		closer := &fakeHedgeCloser{
			orders: map[string]*cexaccount.HedgeOrderStatus{
				"tf-42-c1": filledCloseOrder("CLOSE-42-c1", "tf-42-c1", 0.01),
			},
			liveSeq: []*cexaccount.HedgeSnapshot{{Venue: "binance_futures", Side: "short", SizeBTC: 0.01}, {Side: "flat"}},
		}
		h := &HealthChecker{repo: store, hedge: closer}
		switch dex {
		case db.DexHodlHodl:
			h.hodlhodl = &fakeHedgeHodlSource{completed: true}
			return hedgeReleaseTx(t, dex, map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"}), h, store
		case db.DexMostro:
			h.mostro = &fakeMostroReconciler{complete: true}
			return hedgeReleaseTx(t, dex, map[string]any{"exchange": "mostro", "mostro_trade_ref": "node:order:42"}), h, store
		case db.DexRoboSats:
			h.robosats = &fakeRoboSatsOrders{pos: &robosats.Position{Status: robosats.StatusSuccessfulTrade}}
			return hedgeReleaseTx(t, dex, map[string]any{"exchange": "robosats", "position_id": "4242", "coordinator_id": "satstralia"}), h, store
		case db.DexBisq:
			h.bisq = &fakeBisqPositionSource{trade: &bisq.Trade{IsPayoutPublished: true, PayoutTxID: "payout-1"}}
			h.btc = &fakeBitcoinTransactionSource{status: &bitcoin.TxStatus{TxID: "payout-1", StatusLabel: "mempool"}}
			return hedgeReleaseTx(t, dex, map[string]any{"exchange": "bisq", "trade_id": "trade-1"}), h, store
		default:
			t.Fatalf("unexpected dex %q", dex)
			return nil, nil, nil
		}
	}

	for _, dex := range []db.DexPlatform{db.DexHodlHodl, db.DexMostro, db.DexRoboSats, db.DexBisq} {
		t.Run(string(dex), func(t *testing.T) {
			tx, h, store := build(t, dex)
			if err := h.verifyDexPositionReleased(context.Background(), tx); err != nil {
				t.Fatal(err)
			}
			if !tx.TransactionComplete {
				t.Fatal("transaction did not complete after the hedge close verified")
			}
			closer := h.hedge.(*fakeHedgeCloser)
			if len(closer.closes) != 1 {
				t.Fatalf("close placements = %d, want 1", len(closer.closes))
			}
			call := closer.closes[0]
			if call.venue != "binance_futures" || call.side != "long" || call.sizeBTC != 0.01 || call.clientOrder != "tf-42-c1" {
				t.Fatalf("close call = %+v, want reduce-only long 0.01 tf-42-c1", call)
			}
			proof := closeProof(t, tx)
			if proof.Proof != "order_fills" || proof.ClosedBTC != 0.01 || proof.ResidualBTC != 0 {
				t.Fatalf("close proof = %+v, want verified order fills", proof)
			}
			if store.updates == 0 {
				t.Fatal("expected the close and completion to be persisted")
			}
			attempts := hedgeCloseAttemptsOf(tx)
			if len(attempts) != 1 || attempts[0].ClientOrderID != "tf-42-c1" || attempts[0].OrderID == "" {
				t.Fatalf("durable close attempts = %+v, want the logged attempt with venue order id", attempts)
			}
		})
	}
}

func TestHedgeCloseResumesUnconfirmedCloseNextTick(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexHodlHodl, map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"})
	store := &fakeTransactionStore{}
	closer := &fakeHedgeCloser{
		orders: map[string]*cexaccount.HedgeOrderStatus{
			"tf-42-c1": {Venue: "binance_futures", OrderID: "CLOSE-42-c1", ClientOrderID: "tf-42-c1", Side: "long", Status: "open"},
		},
		live: &cexaccount.HedgeSnapshot{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
	}
	h := &HealthChecker{repo: store, hedge: closer, hodlhodl: &fakeHedgeHodlSource{completed: true}}

	if err := h.verifyDexPositionReleased(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if tx.TransactionComplete {
		t.Fatal("transaction completed while the close fill was still unconfirmed")
	}
	if len(closer.closes) != 1 || len(hedgeCloseAttemptsOf(tx)) != 1 {
		t.Fatalf("closes=%d attempts=%d, want the attempt logged before placement",
			len(closer.closes), len(hedgeCloseAttemptsOf(tx)))
	}

	// Next tick reloads the persisted row; the venue now reports the fill.
	reloaded := *store.updated
	closer.live = &cexaccount.HedgeSnapshot{Side: "flat"}
	closer.orders["tf-42-c1"] = filledCloseOrder("CLOSE-42-c1", "tf-42-c1", 0.01)
	h2 := &HealthChecker{repo: store, hedge: closer, hodlhodl: &fakeHedgeHodlSource{completed: true}}
	if err := h2.verifyDexPositionReleased(context.Background(), &reloaded); err != nil {
		t.Fatal(err)
	}
	if !reloaded.TransactionComplete {
		t.Fatal("resumed close did not complete after the fill verified")
	}
	if len(closer.closes) != 1 {
		t.Fatalf("resumed tick placed another close (%d total); the logged attempt must be reconciled, not re-placed", len(closer.closes))
	}
}

func TestHedgeClosePartialFillClosesRemainder(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexHodlHodl, map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"})
	store := &fakeTransactionStore{}
	closer := &fakeHedgeCloser{
		orders: map[string]*cexaccount.HedgeOrderStatus{
			"tf-42-c1": {Venue: "binance_futures", OrderID: "CLOSE-42-c1", ClientOrderID: "tf-42-c1", Side: "long", Status: "partially_filled", FilledBTC: 0.006},
		},
		liveSeq: []*cexaccount.HedgeSnapshot{
			{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
			{Venue: "binance_futures", Side: "short", SizeBTC: 0.004},
		},
	}
	h := &HealthChecker{repo: store, hedge: closer, hodlhodl: &fakeHedgeHodlSource{completed: true}}
	if err := h.verifyDexPositionReleased(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if tx.TransactionComplete {
		t.Fatal("transaction completed with 0.004 BTC of residual short exposure")
	}
	if len(closer.closes) != 1 || closer.closes[0].sizeBTC != 0.01 {
		t.Fatalf("first close = %+v, want the full 0.01 residual", closer.closes)
	}

	reloaded := *store.updated
	// The first order is still working, even if a snapshot reports flat or
	// includes a second trade's short. Neither permits a replacement close.
	closer.liveSeq = nil
	for _, live := range []*cexaccount.HedgeSnapshot{{Side: "short", SizeBTC: 0.014}, {Side: "flat"}} {
		closer.live = live
		if err := h.verifyDexPositionReleased(context.Background(), &reloaded); err != nil {
			t.Fatal(err)
		}
		if reloaded.TransactionComplete || len(closer.closes) != 1 {
			t.Fatalf("working close replaced or completed: %+v", closer.closes)
		}
	}
	closer.orders["tf-42-c1"].Status = "canceled"
	closer.orders["tf-42-c2"] = filledCloseOrder("CLOSE-42-c2", "tf-42-c2", 0.004)
	closer.liveSeq = []*cexaccount.HedgeSnapshot{{Venue: "binance_futures", Side: "short", SizeBTC: 0.004}, {Side: "flat"}}
	h2 := &HealthChecker{repo: store, hedge: closer, hodlhodl: &fakeHedgeHodlSource{completed: true}}
	if err := h2.verifyDexPositionReleased(context.Background(), &reloaded); err != nil {
		t.Fatal(err)
	}
	if !reloaded.TransactionComplete {
		t.Fatal("transaction did not complete after the remainder closed")
	}
	if len(closer.closes) != 2 || !hedgeBtcEqual(closer.closes[1].sizeBTC, 0.004) || closer.closes[1].clientOrder != "tf-42-c2" {
		t.Fatalf("second close = %+v, want 0.004 under a fresh id", closer.closes)
	}
	proof := closeProof(t, &reloaded)
	if !hedgeBtcEqual(proof.ClosedBTC, 0.01) || !hedgeBtcEqual(proof.ResidualBTC, 0) {
		t.Fatalf("close proof = %+v, want the summed fills", proof)
	}
}

func hedgeBtcEqual(a, b float64) bool {
	d := a - b
	return d < 1e-9 && d > -1e-9
}

func TestHedgeCloseLiveFlatCompletesUnqueryableClose(t *testing.T) {
	// Kraken-style: the logged close aged out of the venue's order records, so
	// the fill cannot be proven by id — but the venue reports flat, which
	// proves no exposure of ours remains.
	meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{
		Execution:          map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"},
		HedgeCloseAttempts: []db.HedgeAttemptMeta{{Attempt: 1, ClientOrderID: "tf-42-c1", OrderID: "K-1", Venue: "kraken_futures"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	open, _ := json.Marshal(map[string]any{"venue": "kraken_futures", "instrument": "PF_XBTUSD", "side": "short", "btc_notional": 0.01})
	tx := &db.Transaction{
		ID: 42, Direction: "bid", Dex: db.DexHodlHodl, Status: db.StatusDexPositionReleased,
		TradeMode: "hedgefull_single_collateral", CexBitcoinAmount: 0.01,
		CexCounterPositionOpenDetails: open, DexOfferCreation: meta,
	}
	store := &fakeTransactionStore{}
	closer := &fakeHedgeCloser{
		orderErr: map[string]error{"tf-42-c1": errors.New("order not reported (ambiguous)"), "K-1": errors.New("order not reported (ambiguous)")},
		live:     &cexaccount.HedgeSnapshot{Venue: "kraken_futures", Side: "flat"},
	}
	h := &HealthChecker{repo: store, hedge: closer, hodlhodl: &fakeHedgeHodlSource{completed: true}}
	if err := h.verifyDexPositionReleased(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if !tx.TransactionComplete {
		t.Fatal("transaction did not complete although the venue reports flat")
	}
	if len(closer.closes) != 0 {
		t.Fatalf("placed %d closes although no exposure remains", len(closer.closes))
	}
	if proof := closeProof(t, tx); proof.Proof != "live_flat" {
		t.Fatalf("proof = %q, want live_flat", proof.Proof)
	}
}

func TestHedgeCloseAmbiguousParksWithoutReplacing(t *testing.T) {
	// The logged close is unqueryable AND the venue still shows a short: the
	// fill may have landed (attribution unknown) or not. Re-placing could
	// close another trade's position on the shared instrument, so the row
	// parks for review instead.
	meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{
		Execution:          map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"},
		HedgeCloseAttempts: []db.HedgeAttemptMeta{{Attempt: 1, ClientOrderID: "tf-42-c1", OrderID: "K-1", Venue: "kraken_futures"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	open, _ := json.Marshal(map[string]any{"venue": "kraken_futures", "instrument": "PF_XBTUSD", "side": "short", "btc_notional": 0.01})
	tx := &db.Transaction{
		ID: 42, Direction: "bid", Dex: db.DexHodlHodl, Status: db.StatusDexPositionReleased,
		TradeMode: "hedgefull_single_collateral", CexBitcoinAmount: 0.01,
		CexCounterPositionOpenDetails: open, DexOfferCreation: meta,
	}
	notifier := &fakeAnomalyNotifier{enabled: true}
	reviews := &fakeReviewFlagger{}
	closer := &fakeHedgeCloser{
		orderErr: map[string]error{"tf-42-c1": errors.New("order not reported (ambiguous)"), "K-1": errors.New("order not reported (ambiguous)")},
		live:     &cexaccount.HedgeSnapshot{Venue: "kraken_futures", Side: "short", SizeBTC: 0.01},
	}
	h := &HealthChecker{
		repo: &fakeTransactionStore{}, hedge: closer, hodlhodl: &fakeHedgeHodlSource{completed: true},
		anomaly: notifier, reviews: reviews,
	}
	for i := 0; i < 2; i++ {
		if err := h.verifyDexPositionReleased(context.Background(), tx); err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
	}
	if len(closer.closes) != 0 {
		t.Fatalf("placed %d closes over an unresolved attempt", len(closer.closes))
	}
	if len(reviews.calls) != 1 || reviews.calls[0].reason != "Hedge close needs review" {
		t.Fatalf("review flags = %+v, want one hedge-close flag", reviews.calls)
	}
	if len(notifier.calls) != 1 {
		t.Fatalf("anomaly calls = %d, want one deduplicated alert", len(notifier.calls))
	}
}

func TestHedgeCloseUnusableRowParksForReview(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexHodlHodl, map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"})
	tx.CexCounterPositionOpenDetails = json.RawMessage(`{"venue":"mystery_futures","side":"short","btc_notional":0.01}`)
	reviews := &fakeReviewFlagger{}
	h := &HealthChecker{
		repo: &fakeTransactionStore{}, hedge: &fakeHedgeCloser{},
		hodlhodl: &fakeHedgeHodlSource{completed: true}, reviews: reviews,
	}
	if err := h.verifyDexPositionReleased(context.Background(), tx); err != nil {
		t.Fatalf("unusable hedge data should park quietly, got %v", err)
	}
	if tx.TransactionComplete {
		t.Fatal("transaction completed with an unclosable hedge")
	}
	if len(reviews.calls) != 1 {
		t.Fatalf("review flags = %+v, want the row flagged", reviews.calls)
	}
}

func TestHedgeCloseSkippedWithoutOpenHedge(t *testing.T) {
	// Hedgeless rows and rows with no recorded open complete on DEX evidence
	// alone, without a closer configured.
	hedgeless := &db.Transaction{
		ID: 43, Direction: "bid", Dex: db.DexHodlHodl, Status: db.StatusDexPositionReleased,
		TradeMode: "hedgeless_double_collateral", BTCPoolRefillStatus: "restored",
		DexOfferCreation: json.RawMessage(`{"execution":{"exchange":"hodlhodl","contract_id":"c-2"}}`),
	}
	legacy := &db.Transaction{
		ID: 44, Direction: "bid", Dex: db.DexHodlHodl, Status: db.StatusDexPositionReleased,
		DexOfferCreation: json.RawMessage(`{"execution":{"exchange":"hodlhodl","contract_id":"c-3"}}`),
	}
	for _, tx := range []*db.Transaction{hedgeless, legacy} {
		h := &HealthChecker{repo: &fakeTransactionStore{}, hodlhodl: &fakeHedgeHodlSource{completed: true}}
		if err := h.verifyDexPositionReleased(context.Background(), tx); err != nil {
			t.Fatal(err)
		}
		if !tx.TransactionComplete {
			t.Fatalf("tx %d did not complete although it carries no hedge", tx.ID)
		}
	}
}

func TestHedgeCloseClientOrderIDsFitVenues(t *testing.T) {
	if id := hedgeCloseClientOrderID(42, 1); id != "tf-42-c1" {
		t.Fatalf("id = %q, want tf-42-c1", id)
	}
	huge := hedgeCloseClientOrderID(18446744073709551615, 12)
	if len(huge) > 18 {
		t.Fatalf("hashed id %q exceeds the 18-char INTX limit", huge)
	}
	if hedgeCloseClientOrderID(7, 1) == "tf-7-h1" {
		t.Fatal("close key collides with the open key space")
	}
}

func TestCloseReceiptWithRemainingExposureBlocksCompletion(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexHodlHodl, map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"})
	closer := &fakeHedgeCloser{
		orders:  map[string]*cexaccount.HedgeOrderStatus{"tf-42-c1": filledCloseOrder("close", "tf-42-c1", .01)},
		liveSeq: []*cexaccount.HedgeSnapshot{{Side: "short", SizeBTC: .01}, {Side: "short", SizeBTC: .001}},
	}
	h := HealthChecker{repo: &fakeTransactionStore{}, hedge: closer}
	for i := 0; i < 2; i++ {
		if err := h.completeReleasedTransaction(context.Background(), tx); err != nil {
			t.Fatal(err)
		}
		if tx.TransactionComplete || len(closer.closes) != 1 {
			t.Fatalf("residual exposure ignored or closed twice: %+v", closer.closes)
		}
	}
	closer.liveSeq = []*cexaccount.HedgeSnapshot{{Side: "flat"}}
	if err := h.completeReleasedTransaction(context.Background(), tx); err != nil || !tx.TransactionComplete {
		t.Fatalf("flat position did not settle: %v", err)
	}
}
func TestLegacyKrakenHedgeRequiresManualReview(t *testing.T) {
	for _, instrument := range []string{"PI_XBTUSD", ""} {
		tx := hedgeReleaseTx(t, db.DexHodlHodl, nil)
		tx.CexCounterPositionOpenDetails, _ = json.Marshal(cexaccount.HedgeOpenResult{Venue: "kraken_futures", Instrument: instrument, Side: "short", BTCNotional: .01})
		if _, err := hedgeOpenLegOf(tx); err == nil {
			t.Fatalf("accepted legacy hedge %q", instrument)
		}
	}
}

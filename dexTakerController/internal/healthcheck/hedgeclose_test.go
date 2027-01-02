package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
			h.robosats = &fakeRoboSatsOrders{pos: &robosats.Position{ID: "4242", IsSeller: true, IsTaker: true, Status: robosats.StatusSuccessfulTrade}}
			return hedgeReleaseTx(t, dex, map[string]any{"exchange": "robosats", "position_id": "4242", "coordinator_id": "satstralia"}), h, store
		case db.DexBisq:
			h.bisq = &fakeBisqPositionSource{trade: &bisq.Trade{TradeID: "trade-1", DepositTxID: "deposit-1", IsPayoutPublished: true, PayoutTxID: "payout-1"}}
			h.btc = &fakeBitcoinTransactionSource{status: &bitcoin.TxStatus{TxID: "payout-1", InputTxIDs: []string{"deposit-1"}, Confirmed: true, Confirmations: 1}}
			return hedgeReleaseTx(t, dex, map[string]any{"exchange": "bisq", "trade_id": "trade-1", "deposit_tx_id": "deposit-1"}), h, store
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

func TestHedgeClosesWhenDexPositionTakenAndShortCircuitsAtRelease(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexBisq, map[string]any{"exchange": "bisq", "trade_id": "trade-taken-1", "deposit_tx_id": "deposit-1"})
	tx.Status = db.StatusDexPositionTaken
	store := &fakeTransactionStore{}
	closer := &fakeHedgeCloser{
		orders: map[string]*cexaccount.HedgeOrderStatus{
			"tf-42-c1": filledCloseOrder("CLOSE-42-c1", "tf-42-c1", 0.01),
		},
		liveSeq: []*cexaccount.HedgeSnapshot{
			{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
			{Side: "flat"},
		},
	}
	h := &HealthChecker{
		repo:  store,
		hedge: closer,
		bisq:  &fakeBisqPositionSource{trade: &bisq.Trade{Phase: "DEPOSIT_CONFIRMED"}},
	}

	if err := h.verifyDexPositionTaken(context.Background(), tx); err != nil {
		t.Fatalf("verifyDexPositionTaken: %v", err)
	}
	if tx.TransactionComplete {
		t.Fatal("transaction must not complete while only DexPositionTaken")
	}
	if len(closer.closes) != 1 {
		t.Fatalf("close placements at DexPositionTaken = %d, want 1", len(closer.closes))
	}
	if !hedgeCloseVerified(tx) {
		t.Fatal("expected hedge close proof to be persisted at DexPositionTaken")
	}

	// Later when BTC is released, verifyDexPositionReleased must complete
	// without placing a second close order.
	tx.Status = db.StatusDexPositionReleased
	h.bisq = &fakeBisqPositionSource{trade: &bisq.Trade{TradeID: "trade-taken-1", DepositTxID: "deposit-1", IsPayoutPublished: true, PayoutTxID: "payout-1"}}
	h.btc = &fakeBitcoinTransactionSource{status: &bitcoin.TxStatus{TxID: "payout-1", InputTxIDs: []string{"deposit-1"}, Confirmed: true, Confirmations: 1}}
	if err := h.verifyDexPositionReleased(context.Background(), tx); err != nil {
		t.Fatalf("verifyDexPositionReleased: %v", err)
	}
	if !tx.TransactionComplete {
		t.Fatal("expected transaction to complete after verified payout")
	}
	if len(closer.closes) != 1 {
		t.Fatalf("close placements after release = %d, want 1 (no duplicate close)", len(closer.closes))
	}
}

func TestHedgeCloseBinanceGuardedRetryOnDefinitiveNotFound(t *testing.T) {
	baseTime := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := baseTime
	meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{
		Execution: map[string]any{"exchange": "bisq", "trade_id": "trade-1", "deposit_tx_id": "deposit-1"},
		HedgeCloseAttempts: []db.HedgeAttemptMeta{{
			Attempt:       1,
			ClientOrderID: "tf-42-c1",
			Venue:         "binance_futures",
			Instrument:    "BTCUSDT",
			At:            baseTime.Format(time.RFC3339),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	tx := hedgeReleaseTx(t, db.DexBisq, map[string]any{"exchange": "bisq", "trade_id": "trade-1", "deposit_tx_id": "deposit-1"})
	tx.DexOfferCreation = meta
	store := &fakeTransactionStore{}
	closer := &fakeHedgeCloser{
		orderErr: map[string]error{"tf-42-c1": cexaccount.ErrHedgeOrderNotFound},
		orders: map[string]*cexaccount.HedgeOrderStatus{
			"tf-42-c2": filledCloseOrder("CLOSE-42-c2", "tf-42-c2", 0.01),
		},
		live: &cexaccount.HedgeSnapshot{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
	}
	h := &HealthChecker{
		repo:    store,
		hedge:   closer,
		anomaly: &fakeAnomalyNotifier{enabled: true},
		reviews: &fakeReviewFlagger{},
		now:     func() time.Time { return now },
	}

	// Within the 15s grace window, ErrHedgeOrderNotFound must still park without retrying.
	now = baseTime.Add(5 * time.Second)
	closed, err := h.ensureHedgeClosed(context.Background(), tx)
	if err != nil || closed {
		t.Fatalf("within grace: closed=%v err=%v, want false, nil", closed, err)
	}
	if len(closer.closes) != 0 {
		t.Fatalf("retried during propagation grace window: %+v", closer.closes)
	}

	if store.updated == nil || hedgeCloseAttemptsOf(store.updated)[0].FirstNotFoundAt == nil {
		t.Fatal("first negative lookup was not durable")
	}
	tx = store.updated
	// After a restart a second, sufficiently separated negative lookup
	// and unchanged exposure permit one retry with tf-42-c2.
	now = baseTime.Add(20 * time.Second)
	closer.liveSeq = []*cexaccount.HedgeSnapshot{
		{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
		{Side: "flat"},
	}
	closed, err = h.ensureHedgeClosed(context.Background(), tx)
	if err != nil || !closed {
		t.Fatalf("after grace: closed=%v err=%v, want true, nil", closed, err)
	}
	if len(closer.closes) != 1 || closer.closes[0].clientOrder != "tf-42-c2" {
		t.Fatalf("closes = %+v, want retry with tf-42-c2", closer.closes)
	}
}

func TestHedgeCloseBinanceRetryBlockedWhenLiveSizeChangedOrExhausted(t *testing.T) {
	baseTime := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	later := baseTime.Add(time.Minute)

	// Case 1: live position shrank -> refuse to retry absent attempt.
	meta1, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{
		Execution: map[string]any{"exchange": "bisq", "trade_id": "trade-1", "deposit_tx_id": "deposit-1"},
		HedgeCloseAttempts: []db.HedgeAttemptMeta{{
			Attempt: 1, ClientOrderID: "tf-42-c1", Venue: "binance_futures", At: baseTime.Format(time.RFC3339),
		}},
	})
	tx1 := hedgeReleaseTx(t, db.DexBisq, map[string]any{"exchange": "bisq", "trade_id": "trade-1", "deposit_tx_id": "deposit-1"})
	tx1.DexOfferCreation = meta1
	closer1 := &fakeHedgeCloser{
		orderErr: map[string]error{"tf-42-c1": cexaccount.ErrHedgeOrderNotFound},
		live:     &cexaccount.HedgeSnapshot{Venue: "binance_futures", Side: "short", SizeBTC: 0.006},
	}
	h1 := &HealthChecker{repo: &fakeTransactionStore{}, hedge: closer1, now: func() time.Time { return later }}
	if closed, err := h1.ensureHedgeClosed(context.Background(), tx1); err != nil || closed || len(closer1.closes) != 0 {
		t.Fatalf("unexpected retry when live size shrank: closed=%v err=%v closes=%d", closed, err, len(closer1.closes))
	}

	// Case 2: 3 prior absent attempts -> retry budget exhausted, must park.
	meta2, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{
		Execution: map[string]any{"exchange": "bisq", "trade_id": "trade-1", "deposit_tx_id": "deposit-1"},
		HedgeCloseAttempts: []db.HedgeAttemptMeta{
			{Attempt: 1, ClientOrderID: "tf-42-c1", Venue: "binance_futures", At: baseTime.Format(time.RFC3339)},
			{Attempt: 2, ClientOrderID: "tf-42-c2", Venue: "binance_futures", At: baseTime.Format(time.RFC3339)},
			{Attempt: 3, ClientOrderID: "tf-42-c3", Venue: "binance_futures", At: baseTime.Format(time.RFC3339)},
		},
	})
	tx2 := hedgeReleaseTx(t, db.DexBisq, map[string]any{"exchange": "bisq", "trade_id": "trade-1", "deposit_tx_id": "deposit-1"})
	tx2.DexOfferCreation = meta2
	closer2 := &fakeHedgeCloser{
		orderErr: map[string]error{
			"tf-42-c1": cexaccount.ErrHedgeOrderNotFound,
			"tf-42-c2": cexaccount.ErrHedgeOrderNotFound,
			"tf-42-c3": cexaccount.ErrHedgeOrderNotFound,
		},
		live: &cexaccount.HedgeSnapshot{Venue: "binance_futures", Side: "short", SizeBTC: 0.01},
	}
	h2 := &HealthChecker{repo: &fakeTransactionStore{}, hedge: closer2, now: func() time.Time { return later }}
	if closed, err := h2.ensureHedgeClosed(context.Background(), tx2); err != nil || closed || len(closer2.closes) != 0 {
		t.Fatalf("unexpected retry after budget exhausted: closed=%v err=%v closes=%d", closed, err, len(closer2.closes))
	}
}

func TestHedgeCloseParkedAlertsRepeatPeriodically(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	meta, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{
		Execution:          map[string]any{"exchange": "hodlhodl", "contract_id": "contract-1"},
		HedgeCloseAttempts: []db.HedgeAttemptMeta{{Attempt: 1, ClientOrderID: "tf-42-c1", OrderID: "K-1", Venue: "kraken_futures"}},
	})
	open, _ := json.Marshal(map[string]any{"venue": "kraken_futures", "instrument": "PF_XBTUSD", "side": "short", "btc_notional": 0.01})
	tx := &db.Transaction{
		ID: 42, Direction: "bid", Dex: db.DexHodlHodl, Status: db.StatusDexPositionTaken,
		TradeMode: "hedgefull_single_collateral", CexBitcoinAmount: 0.01,
		CexCounterPositionOpenDetails: open, DexOfferCreation: meta,
	}
	notifier := &fakeAnomalyNotifier{enabled: true}
	closer := &fakeHedgeCloser{
		orderErr: map[string]error{"tf-42-c1": errors.New("ambiguous"), "K-1": errors.New("ambiguous")},
		live:     &cexaccount.HedgeSnapshot{Venue: "kraken_futures", Side: "short", SizeBTC: 0.01},
	}
	h := &HealthChecker{
		repo: &fakeTransactionStore{}, hedge: closer, anomaly: notifier,
		now: func() time.Time { return now },
	}
	// Tick 1 at t=0: sends alert #1.
	if _, err := h.ensureHedgeClosed(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	// Tick 2 at t+5m: suppressed.
	now = now.Add(5 * time.Minute)
	if _, err := h.ensureHedgeClosed(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if len(notifier.calls) != 1 {
		t.Fatalf("alerts after 5m = %d, want 1", len(notifier.calls))
	}
	// Tick 3 at t+16m: repeats alert #2.
	now = now.Add(11 * time.Minute)
	if _, err := h.ensureHedgeClosed(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if len(notifier.calls) != 2 {
		t.Fatalf("alerts after 16m = %d, want 2", len(notifier.calls))
	}
}

type hedgeSnapshotKeys struct{}

func (hedgeSnapshotKeys) GetActiveAPIKeysForProvider(context.Context, string) ([]db.APIKey, error) {
	perms, _ := json.Marshal(map[string]string{cexaccount.PermHedgePositions: cexaccount.PermGranted})
	return []db.APIKey{{ID: 1, APIKey: "test", APISecret: "test", Permissions: perms}}, nil
}
func (hedgeSnapshotKeys) GetTransactionsByCEX(string) ([]db.Transaction, error) { return nil, nil }

func TestHedgeCloseRequiresValidBinanceSnapshotBeforePersistingProof(t *testing.T) {
	var calls atomic.Int32
	responses := []string{`null`, `[{"symbol":"ETHUSDT","positionAmt":"-1"}]`, `[]`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/fapi/v3/positionRisk" || r.URL.Query().Get("symbol") != "BTCUSDT" {
			t.Errorf("unexpected venue call: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responses[calls.Add(1)-1]))
	}))
	defer srv.Close()
	repo := &fakeTransactionStore{}
	h := (&HealthChecker{repo: repo}).WithHedgeCloser(cexaccount.NewService(hedgeSnapshotKeys{}, cexaccount.Config{BinanceFuturesBaseURL: srv.URL}))
	tx := hedgeReleaseTx(t, db.DexHodlHodl, nil)
	for i := range 2 {
		err := h.completeReleasedTransaction(t.Context(), tx)
		if err == nil || calls.Load() != int32(i+1) || tx.TransactionComplete || len(tx.CexCounterPositionCloseDetails) != 0 || repo.updates != 0 {
			t.Fatalf("invalid response %d: calls=%d err=%v completed=%v updates=%d", i, calls.Load(), err, tx.TransactionComplete, repo.updates)
		}
	}
	if err := h.completeReleasedTransaction(t.Context(), tx); err != nil || repo.updated == nil || !repo.updated.TransactionComplete || closeProof(t, repo.updated).Proof != "live_flat" {
		t.Fatalf("valid empty response failed to settle: %v", err)
	}
}

func TestPostTakeRetiresLiveFlatLegPermanently(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexBisq, map[string]any{"exchange": "bisq", "trade_id": "t1"})
	tx.Status = db.StatusDexPositionTaken
	store := &fakeTransactionStore{transactions: []db.Transaction{*tx}}
	closer := &fakeHedgeCloser{liveSeq: []*cexaccount.HedgeSnapshot{{Side: "flat"}, {Side: "short", SizeBTC: .01}}}
	h := &HealthChecker{repo: store, hedge: closer, bisq: &fakeBisqPositionSource{trade: &bisq.Trade{TradeID: "t1"}}}
	h.AfterTake(context.Background(), tx.ID)
	if !hedgeCloseVerified(store.updated) {
		t.Fatal("post-take did not persist flat proof")
	}
	tx = store.updated
	proof := closeProof(t, tx)
	if proof.Proof != "live_flat" || proof.ResidualBTC != 0 || proof.ClosedBTC != 0 {
		t.Fatalf("incorrect live proof %+v", proof)
	}
	for _, residual := range []float64{0, .01} {
		proof.ResidualBTC = residual // Includes a record written by the old worker.
		tx.CexCounterPositionCloseDetails, _ = json.Marshal(proof)
		if err := h.verify(context.Background(), tx); err != nil || len(closer.closes) != 0 || !hedgeCloseVerified(tx) {
			t.Fatalf("retired leg consumed a later short: %v %+v", err, closer.closes)
		}
	}
}

func TestBisqReleaseBeforeFirstTickClosesWithoutWaitingForPayout(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexBisq, map[string]any{"exchange": "bisq", "trade_id": "t1"})
	closer := &fakeHedgeCloser{orders: map[string]*cexaccount.HedgeOrderStatus{"tf-42-c1": filledCloseOrder("CLOSE-42-c1", "tf-42-c1", .01)}, liveSeq: []*cexaccount.HedgeSnapshot{{Side: "short", SizeBTC: .01}, {Side: "flat"}}}
	h := &HealthChecker{repo: &fakeTransactionStore{}, hedge: closer, bisq: &fakeBisqPositionSource{trade: &bisq.Trade{TradeID: "t1"}}}
	if err := h.verify(context.Background(), tx); err != nil || !hedgeCloseVerified(tx) || tx.TransactionComplete || len(closer.closes) != 1 {
		t.Fatalf("waiting for payout: err=%v closed=%v complete=%v", err, hedgeCloseVerified(tx), tx.TransactionComplete)
	}
}

func TestNoBinanceRetryAfterWindowOrOnUnresolvedOrder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		age   time.Duration
		state string
		ack   string
	}{
		{"old", 24 * time.Hour, "", ""}, {"acknowledged", time.Minute, "", "12345"}, {"working", time.Hour, "open", "12345"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := hedgeReleaseTx(t, db.DexBisq, nil)
			now := time.Now().UTC()
			tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(db.DexOfferMeta{HedgeCloseAttempts: []db.HedgeAttemptMeta{{Attempt: 1, ClientOrderID: "tf-42-c1", OrderID: tc.ack, Venue: "binance_futures", At: now.Add(-tc.age).Format(time.RFC3339)}}})
			closer := &fakeHedgeCloser{live: &cexaccount.HedgeSnapshot{Side: "short", SizeBTC: .01}}
			if tc.state != "" {
				closer.orders = map[string]*cexaccount.HedgeOrderStatus{"tf-42-c1": {ClientOrderID: "tf-42-c1", OrderID: tc.ack, Status: tc.state}}
			} else {
				closer.orderErr = map[string]error{"tf-42-c1": cexaccount.ErrHedgeOrderNotFound}
			}
			reviews := &fakeReviewFlagger{}
			h := &HealthChecker{repo: &fakeTransactionStore{}, hedge: closer, reviews: reviews, now: func() time.Time { return now }}
			if closed, err := h.ensureHedgeClosed(context.Background(), tx); err != nil || closed || len(closer.closes) != 0 || len(reviews.calls) != 1 {
				t.Fatalf("closed=%t err=%v closes=%d reviews=%d", closed, err, len(closer.closes), len(reviews.calls))
			}
		})
	}
}

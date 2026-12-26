package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"dexTakerController/internal/testdb"
)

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
	if id != "payout" || addr != "ours" || minimum != 1000000 || deposit != "deposit" {
		return nil, errors.New("wrong escrow")
	}
	return c.proof, nil
}

var crashAfterRefundFill = errors.New("simulated crash after exchange fill")

type refundVenue struct {
	crashAfterFill bool
	*accountAwareFakeHedge
	store      *fakeTransactionStore
	readIntent func() *db.Transaction
	opens      int
	timeout    bool
}

func (v *refundVenue) QueryHedgeOrderForAccount(ctx context.Context, venue, instrument, id, clientID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOrderStatus, error) {
	if clientID == "tf-42-r1" && v.orderSide != "short" {
		return nil, cexaccount.ErrHedgeOrderNotFound
	}
	order, err := v.accountAwareFakeHedge.QueryHedgeOrderForAccount(ctx, venue, instrument, id, clientID, account)
	if order != nil && clientID == "tf-42-r1" {
		order.OrderID = "replacement-1"
	}
	return order, err
}

func (v *refundVenue) CheckHedgeInstrumentForAccount(context.Context, string, string, float64, *db.HedgeAccountIdentity) error {
	return nil
}
func (v *refundVenue) CheckHedgeMarginForAccount(context.Context, string, string, float64, float64, float64, *db.HedgeAccountIdentity) error {
	return nil
}
func (v *refundVenue) OpenHedgeForAccount(_ context.Context, venue, instrument, side string, size, leverage float64, clientID string, account *db.HedgeAccountIdentity) (*cexaccount.HedgeOpenResult, error) {
	v.opens++
	tx := v.store.updated
	if v.readIntent != nil {
		tx = v.readIntent()
	}
	if tx == nil || tx.Status != db.StatusTransactionNeedsReview {
		return nil, errors.New("missing review fence")
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil || meta.RefundHedge == nil || meta.RefundHedge.ClientOrderID != clientID || clientID != "tf-42-r1" || account.APIKeyID != 42 || venue != "binance_futures" || instrument != "BTCUSDT" || side != "short" || size != .01 {
		return nil, errors.New("invalid or unpersisted replacement")
	}
	if v.timeout {
		return nil, context.DeadlineExceeded
	}
	v.fill()
	if v.crashAfterFill {
		panic(crashAfterRefundFill)
	}
	return &cexaccount.HedgeOpenResult{OrderID: "replacement-1", ClientOrderID: clientID}, nil
}
func (v *refundVenue) fill() {
	v.orderFilled, v.orderSide, v.orderSizeBTC = true, "short", .01
	v.liveSnap = &cexaccount.HedgeSnapshot{Side: "short", SizeBTC: .01}
}

func refundFixture(t *testing.T) (*HealthChecker, *db.Transaction, *refundVenue) {
	t.Helper()
	store := &fakeTransactionStore{}
	v := &refundVenue{accountAwareFakeHedge: &accountAwareFakeHedge{liveSnap: &cexaccount.HedgeSnapshot{Side: "flat"}}, store: store}
	b := &refundBisq{&fakeBisqPositionSource{trade: &bisq.Trade{TradeID: "t1", HasFailed: true, PayoutTxID: "payout", DepositTxID: "deposit", TradeAmountSats: 1000000, ContractAsJSON: `{"takerPayoutAddressString":"ours"}`}}, 1000000}
	chain := &refundChain{&fakeBitcoinTransactionSource{}, &bitcoin.FundingProof{TxID: "payout", Address: "ours", AmountSats: 1000000, Confirmations: 1}}
	h := &HealthChecker{repo: store, hedge: v, bisq: b, btc: chain, reviews: &fakeReviewFlagger{}}
	tx := hedgeReleaseTx(t, db.DexBisq, nil)
	tx.Status = db.StatusDexPositionTaken
	tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(db.DexOfferMeta{Execution: map[string]any{"exchange": "bisq", "trade_id": "t1", "deposit_tx_id": "deposit"}, BisqExecution: &db.BisqExecutionPlan{TradeAmountSats: 1000000, SecurityDepositSats: 100000}})
	tx.CexCounterPositionOpenDetails, _ = json.Marshal(cexaccount.HedgeOpenResult{Venue: "binance_futures", Instrument: "BTCUSDT", Side: "short", BTCNotional: .01, Account: &db.HedgeAccountIdentity{APIKeyID: 42}})
	leg, err := hedgeOpenLegOf(tx)
	if err != nil {
		t.Fatal(err)
	}
	h.recordCloseProof(tx, leg, .01, "order_fills", &cexaccount.HedgeSnapshot{Side: "flat"})
	return h, tx, v
}

func TestFailureCannotCloseOriginalOrOpenOnAmbiguousRefund(t *testing.T) {
	for _, reason := range []string{"before first tick", "disputed without payout", "partial return", "wallet unconfirmed", "fiat received", "deposit changed", "another position", "intent write failed", "unresolved close"} {
		t.Run(reason, func(t *testing.T) {
			h, tx, v := refundFixture(t)
			b := h.bisq.(*refundBisq)
			switch reason {
			case "before first tick":
				tx.CexCounterPositionCloseDetails = nil
				v.liveSnap = &cexaccount.HedgeSnapshot{Side: "short", SizeBTC: .01}
			case "disputed without payout":
				b.trade.HasFailed = false
				b.trade.DisputeState = "MEDIATION_REQUESTED"
				b.trade.PayoutTxID = ""
			case "partial return":
				h.btc.(*refundChain).proof.AmountSats = 999999
			case "wallet unconfirmed":
				b.balance = 0
			case "fiat received":
				tx.DexFiatArrival = json.RawMessage(`{"source":"manual"}`)
			case "deposit changed":
				b.trade.DepositTxID = "unrelated"
			case "another position":
				v.liveSnap = &cexaccount.HedgeSnapshot{Side: "short", SizeBTC: .01}
			case "intent write failed":
				v.store.updateErr = db.ErrStaleTransaction
			case "unresolved close":
				meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
				meta.HedgeCloseAttempts = []db.HedgeAttemptMeta{{ClientOrderID: "tf-42-c1", At: time.Now().Add(-time.Minute).Format(time.RFC3339)}}
				tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
			}
			err := h.verify(context.Background(), tx)
			if (reason == "intent write failed") != errors.Is(err, db.ErrStaleTransaction) || v.opens != 0 || v.closeCalls != 0 || tx.TransactionComplete {
				t.Fatalf("err=%v opens=%d closes=%d", err, v.opens, v.closeCalls)
			}
		})
	}
}

func TestRefundPlacementIsSingleShotEvenAcrossTimeoutAndRestart(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		h, tx, v := refundFixture(t)
		v.timeout = timeout
		err := h.verify(context.Background(), tx)
		if timeout != errors.Is(err, context.DeadlineExceeded) || v.opens != 1 || tx.Status != db.StatusTransactionNeedsReview {
			t.Fatalf("timeout=%v err=%v opens=%d status=%v", timeout, err, v.opens, tx.Status)
		}
		restart := &HealthChecker{repo: v.store, hedge: v}
		tx = v.store.updated
		if timeout {
			if err := restart.verify(context.Background(), tx); !errors.Is(err, cexaccount.ErrHedgeOrderNotFound) {
				t.Fatalf("unknown result: %v", err)
			}
			v.fill()
		}
		if err := restart.verify(context.Background(), tx); err != nil {
			t.Fatal(err)
		}
		meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil || meta.RefundHedge == nil || !meta.RefundHedge.Verified || meta.RefundHedge.Proof != "bisq:payout" || tx.TransactionComplete || v.opens != 1 || v.closeCalls != 0 {
			t.Fatalf("unsafe recovery: %+v opens=%d closes=%d", meta.RefundHedge, v.opens, v.closeCalls)
		}
		v.liveSnap = &cexaccount.HedgeSnapshot{Side: "flat"}
		if err := restart.verify(context.Background(), tx); err != nil || v.opens != 1 {
			t.Fatalf("reopened hedge after operator closed it: %v", err)
		}
	}
}

type refundRobo struct {
	*fakeRoboSatsOrders
	returned bool
}

func (r *refundRobo) RoboSatsEscrowReturned(_ context.Context, id uint, ref, hash string, sats int64) error {
	if !r.returned || id != 42 || ref != "lake:123" || hash != "escrow" || sats != 1000000 {
		return errors.New("unverified hold payment")
	}
	return nil
}
func TestRoboSatsCancellationRequiresEscrowReturn(t *testing.T) {
	h, tx, v := refundFixture(t)
	tx.Dex = db.DexRoboSats
	tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(db.DexOfferMeta{SelectedOffer: json.RawMessage(`{"quote_id":"q"}`), Execution: map[string]any{"exchange": "robosats", "position_id": "123", "coordinator_id": "lake", "payment_hash": "escrow"}})
	tx.CexToDexWithdrawalTxDetails, _ = json.Marshal(db.CexToDexRelayDetails{AmountSat: 1000000, PaymentHash: "escrow"})
	src := &refundRobo{fakeRoboSatsOrders: &fakeRoboSatsOrders{pos: &robosats.Position{ID: "123", Status: robosats.StatusCancelled}}}
	h.robosats = src
	if err := h.verify(context.Background(), tx); err != nil || v.opens != 0 {
		t.Fatalf("unproven return: %v", err)
	}
	src.returned = true
	if err := h.verify(context.Background(), tx); err != nil || v.opens != 1 || tx.Status != db.StatusTransactionNeedsReview {
		t.Fatalf("verified return: %v opens=%d", err, v.opens)
	}
}

// Restart after the exchange accepts the replacement but before its response
// reaches the worker. Only the PostgreSQL intent and the venue fill survive.
func TestTakeDisputeAndLostRefundResponsePostgres(t *testing.T) {
	database := testdb.Open(t)
	if err := database.AutoMigrate(&db.Transaction{}); err != nil {
		t.Fatal(err)
	}
	h, tx, v := refundFixture(t)
	tx.CexCounterPositionCloseDetails = nil
	v.liveSnap = &cexaccount.HedgeSnapshot{Side: "short", SizeBTC: .01}
	b := h.bisq.(*refundBisq)
	b.trade.HasFailed = false
	b.trade.PayoutTxID = ""
	if err := database.Create(tx).Error; err != nil {
		t.Fatal(err)
	}
	repo := db.NewTransactionRepository(database)
	h.repo, h.reviews = repo, repo
	reload := func() *db.Transaction {
		row, err := repo.GetTransaction(tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	ctx := context.Background()
	if err := db.WithLockedTrade(ctx, repo, tx, func(*db.Transaction) error { h.AfterTake(ctx, tx.ID); return nil }); err != nil {
		t.Fatal(err)
	}
	if v.closeCalls != 1 || !hedgeCloseVerified(reload()) {
		t.Fatalf("initial short not retired: closes=%d", v.closeCalls)
	}
	b.trade.DisputeState = "MEDIATION_REQUESTED"
	if err := h.Run(ctx); err != nil || v.opens != 0 {
		t.Fatalf("dispute opened a hedge: %v", err)
	}
	b.trade.HasFailed = true
	b.trade.PayoutTxID = "payout"
	v.readIntent = reload
	v.crashAfterFill = true
	func() {
		defer func() {
			if got := recover(); got != crashAfterRefundFill {
				t.Fatalf("expected interruption after fill, got %v", got)
			}
		}()
		_ = h.Run(ctx)
	}()
	row := reload()
	meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
	if err != nil || meta.RefundHedge == nil || meta.RefundHedge.OrderID != "" || meta.RefundHedge.Verified || row.Status != db.StatusTransactionNeedsReview {
		t.Fatalf("lost durable intent: %+v %v", meta.RefundHedge, err)
	}
	restart := &HealthChecker{repo: db.NewTransactionRepository(database), hedge: v}
	if err := restart.Run(ctx); err != nil {
		t.Fatal(err)
	}
	row = reload()
	meta, err = db.ParseDexOfferCreation(row.DexOfferCreation)
	if err != nil || meta.RefundHedge == nil || !meta.RefundHedge.Verified || row.TransactionComplete || v.opens != 1 || v.closeCalls != 1 {
		t.Fatalf("recovery=%+v err=%v opens=%d closes=%d", meta.RefundHedge, err, v.opens, v.closeCalls)
	}
}

package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	lnd "dexTakerController/internal/wallethub"
)

func TestRoboSatsDoesNotRetryAnAmbiguousInitialHedge(t *testing.T) {
	svc := happyFake()
	svc.hedgeErr = errors.New("lost hedge response")
	order := Order{Dex: "robosats", QuoteID: "q", HedgeVenue: "binance_futures", HedgeSide: "short", HedgeNotionalBTC: 0.01}
	if _, err := New(svc, newFakeStore()).openHedgeWithRetry(context.Background(), order, 0); err == nil {
		t.Fatal("ambiguous hedge accepted")
	}
	if svc.hedgeCallCount != 1 {
		t.Fatal("hedge was retried")
	}
	if routingFeeLimit(order) != 0 {
		t.Fatal("zero quoted routing budget was increased")
	}
}

type roboMemory struct {
	firstSpendErr error
	*fakeStore
	job     db.RoboSatsJob
	session *robosats.Session
	quote   *db.ExecutionQuote
}

func (r *roboMemory) AdmitRoboSats(context.Context, string, json.RawMessage, *robosats.Session) (uint, error) {
	return 0, fmt.Errorf("unexpected admission")
}
func (r *roboMemory) LoadExecutionQuote(context.Context, string) (*db.ExecutionQuote, error) {
	return r.quote, nil
}
func (r *roboMemory) RoboSatsJobs(context.Context) ([]db.RoboSatsJob, error) {
	return []db.RoboSatsJob{r.job}, nil
}
func (r *roboMemory) AbortUnspentRoboSats(ctx context.Context, id uint, reason string) error {
	r.rows[id].TransactionComplete = true
	r.rows[id].SetStatus(db.StatusTransactionNeedsReview, reason)
	return r.SetRoboSatsJob(ctx, id, "done", reason)
}
func (r *roboMemory) SetRoboSatsJob(_ context.Context, _ uint, state, reason string) error {
	r.job.State, r.job.LastError = state, reason
	return nil
}
func (r *roboMemory) LockRoboSatsExecution(context.Context, uint) (func(), error) {
	return func() {}, nil
}
func (r *roboMemory) LockRoboSats(context.Context, uint64) (func(), error) { return func() {}, nil }
func (r *roboMemory) LoadRoboSatsSession(context.Context, uint64) (*robosats.Session, error) {
	return r.session, nil
}
func (r *roboMemory) CreateRoboSatsSession(context.Context, *robosats.Session) (*robosats.Session, error) {
	return nil, fmt.Errorf("unexpected session creation")
}
func (r *roboMemory) SaveRoboSatsSession(_ context.Context, s *robosats.Session) error {
	r.session = s
	return nil
}

func TestRoboSatsHedgePlacedButFillUnconfirmed_ParksWithoutRetry(t *testing.T) {
	svc := happyFake()
	svc.livePositions = nil // venue stays flat despite the placement receipt
	order := Order{Dex: "robosats", QuoteID: "q", HedgeVenue: "binance_futures", HedgeSide: "short", HedgeNotionalBTC: 0.01}
	if _, err := New(svc, newFakeStore()).openHedgeWithRetry(context.Background(), order, 0); err == nil {
		t.Fatal("unconfirmed robo hedge accepted")
	}
	if svc.hedgeCallCount != 1 {
		t.Fatal("hedge was retried")
	}
}

func TestRoboSatsHedgeConfirmed_Accepted(t *testing.T) {
	svc := happyFake() // baseline flat, then the short present
	order := Order{Dex: "robosats", QuoteID: "q", HedgeVenue: "binance_futures", HedgeSide: "short", HedgeNotionalBTC: 0.01}
	hedge, err := New(svc, newFakeStore()).openHedgeWithRetry(context.Background(), order, 0)
	if err != nil {
		t.Fatalf("confirmed robo hedge rejected: %v", err)
	}
	if hedge.OrderID != "hedge-456" {
		t.Fatalf("order_id = %q, want hedge-456", hedge.OrderID)
	}
}

func TestBoundAdmissionDoesNotRepeatPreflightOrMoneyMovement(t *testing.T) {
	r := &roboMemory{fakeStore: newFakeStore(), quote: &db.ExecutionQuote{TransactionID: 42}}
	svc := happyFake()
	id, err := New(svc, r).AdmitRoboSats(context.Background(), Order{QuoteID: "already-bound"})
	if err != nil || id != 42 || svc.spotCallCount != 0 || svc.preTradeCallCount != 0 {
		t.Fatalf("retry id=%d err=%v calls=%d", id, err, svc.spotCallCount)
	}
}

func TestRoboSatsWorkerDoesNotReplayAmbiguousCEXOperations(t *testing.T) {
	for _, status := range []db.TransactionStatus{db.StatusCexTradeflowStarted, db.StatusCexTradeflowNeedsReview, db.StatusCexTradeSuccessful, db.StatusHedgeFailedNeedsReview} {
		t.Run(string(status), func(t *testing.T) {
			r := &roboMemory{fakeStore: newFakeStore(), job: db.RoboSatsJob{TransactionID: 1, State: "running", OrderData: json.RawMessage(`{"Dex":"robosats","QuoteID":"q"}`)}}
			r.CreateTransaction(&db.Transaction{Status: status})
			svc := happyFake()
			tf := New(svc, r)
			// Deliberately stale queued snapshot: the locked reload must win.
			if err := tf.runRoboSatsJob(context.Background(), r, db.RoboSatsJob{TransactionID: 1, State: "queued"}); err != nil {
				t.Fatal(err)
			}
			if r.job.State != "needs_review" || svc.spotCallCount+svc.hedgeCallCount+svc.withdrawCallCount != 0 {
				t.Fatal("ambiguous CEX operation replayed")
			}
		})
	}
}

func TestRoboSatsHedgelessResumeRefillsOnceFromDurableEscrow(t *testing.T) {
	order := hedgelessOrder("robosats")
	order.RoutingFeeAllowanceSat = 10
	order.QuoteID = "q"
	order.SelectedOffer = json.RawMessage(`{"exchange":"robosats","offer_id":"offer-1","venue_coordinator_id":"lake","quote_id":"q"}`)
	r := &roboMemory{fakeStore: newFakeStore()}
	id, err := createHedgelessRow(r, order, 0.1, "bc1qlnd")
	if err != nil {
		t.Fatal(err)
	}
	r.session = &robosats.Session{Funded: true, PreparationComplete: true, Phase: robosats.PhaseEscrowLocked, Request: robosats.TakeRequest{RequestID: uint64(id), BondFeeSat: 5, EscrowFeeSat: 5}, Payments: map[string]*robosats.Payment{"escrow": {AmountSat: 1800000, Hash: "escrow"}}}
	raw, _ := json.Marshal(order)
	r.job = db.RoboSatsJob{TransactionID: id, State: "running", OrderData: raw}
	svc := hedgelessService()
	svc.balances = []float64{0.1} // deliberately lagging LND balance
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"robosats_funded": true, "exchange": "robosats"}}}
	tf := New(svc, r).WithHedgelessExecution(dex, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
	for i := 0; i < 2; i++ {
		if err := tf.runRoboSatsJob(context.Background(), r, r.job); err != nil {
			t.Fatal(err)
		}
	}
	if svc.refillCalls != 1 || svc.withdrawCallCount != 1 || svc.spotCallCount != 0 || svc.hedgeCallCount != 0 || dex.takeCalls != 1 {
		t.Fatalf("replayed funding/refill: %+v takes=%d", svc, dex.takeCalls)
	}
	if svc.refillAmounts[0] < 0.018 {
		t.Fatal("lagging balance suppressed committed escrow refill")
	}
	tx, _ := r.GetTransaction(id)
	if tx.Status != db.StatusDexPositionTaken {
		t.Fatalf("funded trade regressed: %s", tx.Status)
	}
}

func TestRoboSatsPreparationPreservesListingAndChecksCoordinator(t *testing.T) {
	for _, mode := range []string{"hedgeless", "hedged"} {
		t.Run(mode, func(t *testing.T) {
			store := newFakeStore()
			selected := json.RawMessage(`{"venue_coordinator_id":"lake","offer_id":"42","quote_id":"q"}`)
			meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{SelectedOffer: selected})
			if err != nil {
				t.Fatal(err)
			}
			listingID := int64(11)
			tx := &db.Transaction{Dex: db.DexRoboSats, Status: db.StatusTransactionNeedsReview, DexOfferID: "42", DexOfferDBID: &listingID, DexOfferCreation: meta}
			if err := store.CreateTransaction(tx); err != nil {
				t.Fatal(err)
			}
			order := Order{TransactionID: tx.ID, QuoteID: "q", OfferID: "42", Dex: "robosats", SelectedOffer: json.RawMessage(`{"venue_coordinator_id":"temple"}`)}
			prepare := func() (uint, error) {
				if mode == "hedgeless" {
					return createHedgelessRow(store, order, 0.1, "dest")
				}
				return createTradeflowRow(store, order, "dest", "")
			}
			if _, err := prepare(); err == nil {
				t.Fatal("prepared wrong coordinator")
			}
			order.SelectedOffer = selected
			id, err := prepare()
			if err != nil {
				t.Fatal(err)
			}
			got, err := store.GetTransaction(id)
			if err != nil || got.DexOfferDBID == nil || *got.DexOfferDBID != listingID {
				t.Fatalf("lost listing: %+v %v", got, err)
			}
		})
	}
}

func queuedRoboSats(t *testing.T, o Order) (*roboMemory, Order) {
	t.Helper()
	r := &roboMemory{fakeStore: newFakeStore(), session: &robosats.Session{}}
	o.Dex = "robosats"
	o.QuoteID = "q"
	o.ResolvedRoute.ResolvedAt = time.Now().UTC().Format(time.RFC3339Nano)
	o.SelectedOffer = json.RawMessage(`{"venue_coordinator_id":"lake","quote_id":"q"}`)
	meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{SelectedOffer: o.SelectedOffer})
	if err != nil {
		t.Fatal(err)
	}
	tx := &db.Transaction{Dex: db.DexRoboSats, DexOfferID: o.OfferID, Status: db.StatusTransactionNeedsReview, DexOfferCreation: meta}
	if err := r.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	r.job = db.RoboSatsJob{TransactionID: tx.ID, State: "queued", OrderData: raw}
	r.quote = &db.ExecutionQuote{ID: o.QuoteID, TransactionID: tx.ID, Exchange: o.Dex, OfferID: o.OfferID,
		CoordinatorID: "lake", Route: o.ResolvedRoute, ExpiresAt: time.Now().Add(time.Minute)}
	return r, o
}

func TestQueuedRoboSatsRejectsStaleOrMismatchedQuote(t *testing.T) {
	for name, change := range map[string]func(*db.ExecutionQuote){
		"expired":           func(q *db.ExecutionQuote) { q.ExpiresAt = time.Now() },
		"wrong transaction": func(q *db.ExecutionQuote) { q.TransactionID++ },
		"wrong coordinator": func(q *db.ExecutionQuote) { q.CoordinatorID = "other" },
		"missing route":     func(q *db.ExecutionQuote) { q.Route = nil },
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := queuedRoboSats(t, persistOrder())
			change(r.quote)
			svc := happyFake()
			tf := New(svc, r).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
			if err := tf.runRoboSatsJob(context.Background(), r, r.job); err != nil {
				t.Fatal(err)
			}
			wantState := "needs_review"
			if name == "expired" {
				wantState = "done"
			}
			if r.job.State != wantState || r.only(t).TransactionComplete != (name == "expired") || r.job.LastError == "" || r.only(t).Status != db.StatusTransactionNeedsReview {
				t.Fatalf("wrong disposition: %s %q", r.job.State, r.job.LastError)
			}
			if svc.preTradeCallCount+svc.spotCallCount+svc.hedgeCallCount+svc.withdrawCallCount != 0 {
				t.Fatal("invalid job reached preflight or execution")
			}
		})
	}
}

// The release worker parks a paid trade while its RoboSats job is still running.
// The runner must not replace that reason with its own generic one.
func TestRunningRoboSatsJobKeepsTheReleaseWorkersReason(t *testing.T) {
	for name, tc := range map[string]struct {
		arrival    json.RawMessage
		wantReason string
	}{
		"fiat arrived":    {json.RawMessage(`{"bank":"kraken"}`), "release refused: order in dispute"},
		"no fiat arrival": {nil, "worker stopped before preparation completed; inspect before restarting"},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := queuedRoboSats(t, persistOrder())
			r.job.State = "running"
			if err := mutateRow(r, r.job.TransactionID, func(tx *db.Transaction) {
				tx.DexFiatArrival = tc.arrival
				tx.SetStatus(db.StatusTransactionNeedsReview, "release refused: order in dispute")
			}); err != nil {
				t.Fatal(err)
			}
			tf := New(happyFake(), r).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
			if err := tf.runRoboSatsJob(context.Background(), r, r.job); err != nil {
				t.Fatal(err)
			}
			tx := r.only(t)
			if r.job.State != "needs_review" || r.job.LastError != tc.wantReason || tx.StatusReason == nil || *tx.StatusReason != tc.wantReason {
				t.Fatalf("job=%s %q reason=%v, want %q", r.job.State, r.job.LastError, tx.StatusReason, tc.wantReason)
			}
		})
	}
}

type slowRoboPreflight struct{ *fakeHedgelessDEX }

func (d slowRoboPreflight) CheckRoboSats(context.Context, dexaccount.OfferInput) error {
	time.Sleep(time.Second)
	return nil
}

func TestQueuedRoboSatsExpiresDuringPreflight(t *testing.T) {
	for _, mode := range []string{"hedgefull_single_collateral", "hedgeless_double_collateral"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := persistOrder()
				o.TradeMode, o.ResolvedRoute.TradeMode = mode, mode
				o.RequiredBTCLiquidity = o.BTCAmount
				r, _ := queuedRoboSats(t, o)
				r.quote.ExpiresAt = time.Now().Add(time.Second)
				svc, dex, wallet := hedgelessService(), &fakeHedgelessDEX{}, &fakeHedgelessWallet{}
				tf := New(svc, r).WithHedgelessExecution(slowRoboPreflight{dex}, wallet).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
				if err := tf.runRoboSatsJob(context.Background(), r, r.job); err != nil {
					t.Fatal(err)
				}
				if r.job.State != "done" || !r.only(t).TransactionComplete || !strings.Contains(r.job.LastError, "expired") {
					t.Fatalf("unused admission not retired: %s %q", r.job.State, r.job.LastError)
				}
				if svc.spotCallCount+dex.takeCalls+wallet.sendCalls+wallet.payCalls != 0 || r.session.PreparationComplete {
					t.Fatal("expired job started a financial operation")
				}
			})
		})
	}
}

func TestRoboSatsAdmissionRetiresOnlyBeforeSubmission(t *testing.T) {
	for _, cause := range []error{cexaccount.ErrSpotNotSubmitted, cexaccount.ErrSpotNotFilled, context.DeadlineExceeded} {
		r, _ := queuedRoboSats(t, persistOrder())
		svc := happyFake()
		svc.spotErr = cause
		tf := New(svc, r).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
		err := tf.runRoboSatsJob(context.Background(), r, r.job)
		unused := errors.Is(cause, cexaccount.ErrNothingBought)
		if svc.spotCallCount != 1 || (r.job.State == "done") != unused || r.only(t).TransactionComplete != unused || svc.hedgeCallCount+svc.withdrawCallCount != 0 {
			t.Fatalf("cause=%v state=%s err=%v complete=%t", cause, r.job.State, err, r.only(t).TransactionComplete)
		}
	}
}

func TestQueuedRoboSatsStartsMatchingAdmissionOnce(t *testing.T) {
	r, o := queuedRoboSats(t, persistOrder())
	svc := happyFake()
	tf := New(svc, r).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
	if err := tf.runRoboSatsJob(context.Background(), r, r.job); err != nil {
		t.Fatal(err)
	}
	if got := r.only(t); got.Status != db.StatusCexCryptoWithdrawalInitiated || got.ID != r.job.TransactionID {
		t.Fatalf("wrong admission after execution: %d %s", got.ID, got.Status)
	}
	o.TransactionID = r.job.TransactionID
	if _, err := tf.Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if svc.spotCallCount != 1 || svc.hedgeCallCount != 1 || svc.withdrawCallCount != 1 {
		t.Fatal("admitted job did not execute exactly once")
	}
}

type lockTrackingRoboMemory struct {
	*roboMemory
	lockHeld      bool
	lockAcquires  int
	completedIDs  []uint
	completeCheck func()
}

func (m *lockTrackingRoboMemory) LockExecution(context.Context) (func(), error) {
	m.lockHeld = true
	m.lockAcquires++
	return func() { m.lockHeld = false }, nil
}

func (m *lockTrackingRoboMemory) CompleteRoboSats(_ context.Context, id uint) error {
	if m.completeCheck != nil {
		m.completeCheck()
	}
	m.completedIDs = append(m.completedIDs, id)
	return nil
}

type lockCheckRoboAPI struct {
	onGetRobot func()
}

func (a lockCheckRoboAPI) GetRobot(context.Context) (robosats.Robot, error) {
	if a.onGetRobot != nil {
		a.onGetRobot()
	}
	return robosats.Robot{"active_order_id": 0}, nil
}
func (a lockCheckRoboAPI) GetPosition(context.Context, string) (*robosats.Position, error) {
	return nil, nil
}
func (a lockCheckRoboAPI) TakeOfferWithAmount(context.Context, string, string) (*robosats.Position, error) {
	return nil, nil
}
func (a lockCheckRoboAPI) GetChatMessages(context.Context, string) (*robosats.ChatThread, error) {
	return nil, nil
}
func (a lockCheckRoboAPI) SendChatMessage(context.Context, string, string) error { return nil }
func (a lockCheckRoboAPI) Identity() *robosats.Identity                          { return nil }

type lockCheckRoboWallet struct {
	onTrack func()
}

func (w lockCheckRoboWallet) DecodeInvoice(context.Context, string) (*lnd.DecodedInvoice, error) {
	return nil, nil
}
func (w lockCheckRoboWallet) HoldPayment(context.Context, string, string, int64) (string, error) {
	return "IN_FLIGHT", nil
}
func (w lockCheckRoboWallet) TrackHoldPayment(_ context.Context, hash string) (string, error) {
	if hash == "bond-hash" {
		return "FAILED", nil
	}
	if w.onTrack != nil {
		w.onTrack()
	}
	return "SUCCEEDED", nil
}

func TestRoboSatsFundedChatAndCompletionDoNotHoldGlobalExecutionLock(t *testing.T) {
	base := &roboMemory{
		fakeStore: newFakeStore(),
		session: &robosats.Session{
			Funded: true,
			Phase:  robosats.PhaseEscrowLocked,
			Request: robosats.TakeRequest{
				RequestID:     1,
				CoordinatorID: "lake",
				OrderID:       "42",
				CredentialID:  1,
			},
			Payments: map[string]*robosats.Payment{
				"escrow": {Purpose: "escrow", Status: "IN_FLIGHT", Hash: "escrow-hash", Submitted: true},
				"bond":   {Purpose: "bond", Status: "IN_FLIGHT", Hash: "bond-hash", Submitted: true},
			},
		},
	}
	store := &lockTrackingRoboMemory{roboMemory: base}
	tx := &db.Transaction{Dex: db.DexRoboSats, Status: db.StatusDexPositionTaken}
	if err := store.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	store.job = db.RoboSatsJob{TransactionID: tx.ID, State: "running", OrderData: json.RawMessage(`{"Dex":"robosats","QuoteID":"q"}`)}

	chatSawLockHeld := false
	chatCalls := 0
	getRobotSawLockHeld := false
	trackSawLockHeld := false
	completeSawLockHeld := false
	store.completeCheck = func() { completeSawLockHeld = store.lockHeld }

	coord := &robosats.Coordinator{
		Store:  base,
		Wallet: lockCheckRoboWallet{onTrack: func() { trackSawLockHeld = store.lockHeld }},
		Token:  func(context.Context, int64) (string, error) { return "tok", nil },
		Dial: func(string, string) (robosats.OrderAPI, error) {
			return lockCheckRoboAPI{onGetRobot: func() { getRobotSawLockHeld = store.lockHeld }}, nil
		},
	}

	tf := New(happyFake(), store).WithRoboSats(coord, true, nil, func(_ context.Context, _ *db.Transaction) error {
		chatCalls++
		chatSawLockHeld = store.lockHeld
		return nil
	})

	// 1. Funded trade in DexPositionTaken runs chat WITHOUT acquiring LockExecution.
	if err := tf.runRoboSatsJob(context.Background(), store, store.job); err != nil {
		t.Fatalf("funded chat pass failed: %v", err)
	}
	if chatCalls != 1 || chatSawLockHeld || store.lockAcquires != 0 {
		t.Fatalf("chatCalls=%d chatSawLockHeld=%v lockAcquires=%d, want chat lock-free", chatCalls, chatSawLockHeld, store.lockAcquires)
	}

	// 2. Completed trade checks GetRobot and TrackHoldPayment WITHOUT LockExecution,
	//    and acquires LockExecution strictly for CompleteRoboSats DB commit.
	tx.Status = db.StatusDexPositionReleased
	tx.DexOfferCreation = roboCompletionMeta(t, "escrow-hash")
	tx.TransactionComplete = true
	if err := store.UpdateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	if err := tf.runRoboSatsJob(context.Background(), store, store.job); err != nil {
		t.Fatalf("completion pass failed: %v", err)
	}
	if getRobotSawLockHeld || trackSawLockHeld {
		t.Fatalf("Tor/LND checks ran under global LockExecution: getRobot=%v track=%v", getRobotSawLockHeld, trackSawLockHeld)
	}
	if !completeSawLockHeld || len(store.completedIDs) != 1 || store.completedIDs[0] != tx.ID || store.lockAcquires != 1 {
		t.Fatalf("CompleteRoboSats locking: held=%v ids=%v acquires=%d", completeSawLockHeld, store.completedIDs, store.lockAcquires)
	}
}

type bondStatusWallet struct {
	lockCheckRoboWallet
	status string
}

func (w bondStatusWallet) TrackHoldPayment(_ context.Context, hash string) (string, error) {
	if hash != "bond-hash" {
		return "", errors.New("wrong payment")
	}
	return w.status, nil
}

func TestRoboSatsReturnRequiresOriginalBondUnlock(t *testing.T) {
	r := &roboMemory{fakeStore: newFakeStore(), session: &robosats.Session{
		Funded: true, Request: robosats.TakeRequest{RequestID: 1},
		Payments: map[string]*robosats.Payment{"bond": {Purpose: "bond", Submitted: true, Hash: "bond-hash", AmountSat: 200_000, Status: "IN_FLIGHT"}},
	}}
	c := &robosats.Coordinator{Store: r}
	tf := New(hedgelessService(), r).WithRoboSats(c, true, nil, nil)
	tx := &db.Transaction{ID: 1, Status: db.StatusDexPositionReleased}
	rc := &recoveryContext{order: hedgelessOrder("robosats"), lndAddr: "pool"}
	ret := &securityDepositReturnDetails{Method: "robosats_automatic_bond_unlock", Status: "initiated", Memo: "hedgeless-deposit-return-1", Destination: "pool"}
	for _, status := range []string{"IN_FLIGHT", "NOT_FOUND", "SUCCEEDED", "FAILED"} {
		c.Wallet = bondStatusWallet{status: status}
		returned, err := tf.depositReturned(t.Context(), tx, rc, ret, "withdrawal")
		if returned != (status == "FAILED") || (err != nil) != (status == "NOT_FOUND" || status == "SUCCEEDED") {
			t.Fatalf("status %s returned=%v err=%v", status, returned, err)
		}
	}
	r.session.Payments["bond"].Status = "FAILED"
	if returned, err := tf.depositReturned(t.Context(), tx, rc, ret, "withdrawal"); returned || err == nil {
		t.Fatal("a payment that never locked was counted as a returned bond")
	}
}
func TestAuditDrainRobo(t *testing.T) {
	r, _ := queuedRoboSats(t, persistOrder())
	svc := happyFake()
	tf := New(svc, r).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, false, nil, nil)
	tf.runRoboSatsOnce(context.Background())
	if svc.spotCallCount > 0 {
		t.Fatalf("spot=%d hedge=%d withdrawal=%d", svc.spotCallCount, svc.hedgeCallCount, svc.withdrawCallCount)
	}
}

func (r *roboMemory) CheckFirstSpend(context.Context, uint, float64) error { return r.firstSpendErr }

func TestQueuedRoboSatsFirstSpendChecksPauseUnderLock(t *testing.T) {
	r, _ := queuedRoboSats(t, persistOrder())
	r.firstSpendErr = db.ErrNewTradesPaused
	svc := happyFake()
	tf := New(svc, r).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
	tf.runRoboSatsOnce(t.Context())
	if r.job.State != "queued" || svc.spotCallCount != 0 {
		t.Fatal("paused job started or lost its reservation")
	}
	r.firstSpendErr = nil
	tf.runRoboSatsOnce(t.Context())
	if svc.spotCallCount != 1 {
		t.Fatal("queued job did not resume once")
	}
}

func TestPreparedRoboSatsRecoveryChecksOriginalQuoteBeforeTake(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		swap, expired, mismatch bool
	}{
		{"expired without spend", false, true, false},
		{"mismatched transaction", false, false, true},
		{"still fresh", false, false, false},
		{"swap already settled", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := hedgelessOrder("robosats")
			o.ResolvedRoute = &db.ResolvedRoute{Provider: "binance", Settlement: "onchain_swap", MarketSide: "bid", TradeMode: o.TradeMode, BTCAmount: o.BTCAmount}
			r, o := queuedRoboSats(t, o)
			o.TransactionID = r.job.TransactionID
			if tc.expired {
				r.quote.ExpiresAt = time.Now().Add(-time.Hour)
			}
			if tc.mismatch {
				r.quote.TransactionID++
			}
			if _, err := createHedgelessRow(r, o, .1, "lnd"); err != nil {
				t.Fatal(err)
			}
			r.job.State = "running"
			r.session.Phase = robosats.PhaseCreated
			dex := &fakeHedgelessDEX{}
			tf := New(hedgelessService(), r).WithHedgelessExecution(dex, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
			if err := tf.markRoboSatsPrepared(t.Context(), o.TransactionID, tc.swap); err != nil {
				t.Fatal(err)
			}
			err := tf.runRoboSatsJob(t.Context(), r, r.job)
			if !tc.swap && (tc.expired || tc.mismatch) {
				if err != nil || dex.takeCalls != 0 || r.job.State != "needs_review" || r.only(t).TransactionComplete {
					t.Fatalf("unspent recovery: takes=%d state=%s err=%v", dex.takeCalls, r.job.State, err)
				}
			} else if dex.takeCalls != 1 {
				t.Fatalf("eligible job failed to resume: %v", err)
			}
		})
	}
}

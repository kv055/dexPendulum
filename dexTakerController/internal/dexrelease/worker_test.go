package dexrelease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/testdb"
)

// fakeStore is an in-memory txStore safe for concurrent use by the
// worker goroutine and test assertions.
type fakeStore struct {
	mu      sync.Mutex
	tx      *db.Transaction
	updates int

	// updated receives a signal on every UpdateTransaction. It is buffered
	// so UpdateTransaction never blocks; tests use it to wait for progress
	// instead of polling unsynchronized fields.
	updated chan struct{}
}

func newFakeStore(tx *db.Transaction) *fakeStore {
	return &fakeStore{tx: tx, updated: make(chan struct{}, 16)}
}

func (f *fakeStore) GetTransaction(id uint) (*db.Transaction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tx == nil || f.tx.ID != id {
		return nil, fmt.Errorf("transaction not found")
	}
	cp := *f.tx
	return &cp, nil
}

func (f *fakeStore) UpdateTransaction(tx *db.Transaction) error {
	f.mu.Lock()
	f.updates++
	cp := *tx
	f.tx = &cp
	f.mu.Unlock()
	select {
	case f.updated <- struct{}{}:
	default:
	}
	return nil
}

// snapshot returns a copy of the stored transaction under lock.
func (f *fakeStore) snapshot() *db.Transaction {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tx == nil {
		return nil
	}
	cp := *f.tx
	return &cp
}

// updateCount returns the number of recorded updates under lock.
func (f *fakeStore) updateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updates
}

// fakeReleaser records calls and returns a canned result/error.
type fakeReleaser struct {
	mu           sync.Mutex
	calls        int
	last         dexaccount.ReleaseInput
	result       *dexaccount.ReleaseResult
	err          error
	returnCalls  int
	lastReturn   dexaccount.SecurityDepositReturnInput
	returnResult *dexaccount.SecurityDepositReturnResult
	returnErr    error
}

func (f *fakeReleaser) ReturnSecurityDeposit(_ context.Context, in dexaccount.SecurityDepositReturnInput) (*dexaccount.SecurityDepositReturnResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.returnCalls++
	f.lastReturn = in
	if f.returnErr != nil {
		return nil, f.returnErr
	}
	return f.returnResult, nil
}

func (f *fakeReleaser) Release(_ context.Context, in dexaccount.ReleaseInput) (*dexaccount.ReleaseResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.last = in
	if f.err != nil {
		return nil, f.err
	}
	return f.result, nil
}

func validManualEvidence() json.RawMessage {
	raw, _ := json.Marshal(db.ManualFiatEvidence{
		AccountID: 1, Source: db.ManualFiatSource,
		Operator:  "operator-alice",
		Timestamp: time.Now().UTC(),
	})
	return raw
}

func fiatArrivedTx() *db.Transaction {
	meta := db.DexOfferMeta{Execution: map[string]any{"exchange": "hodlhodl", "contract_id": "C123"}}
	raw, _ := db.MarshalDexOfferCreation(meta)
	return &db.Transaction{
		ID:               42,
		Dex:              db.DexHodlHodl,
		Status:           db.StatusDexFiatHasArrived,
		FiatAmount:       100,
		FiatCurrency:     "EUR",
		PaymentMethod:    "SEPA",
		DexOfferCreation: raw,
		DexFiatArrival:   validManualEvidence(),
	}
}

func hedgelessBisqFiatArrivedTx() *db.Transaction {
	meta := db.DexOfferMeta{Execution: map[string]any{"exchange": "bisq", "trade_id": "B123"}}
	raw, _ := db.MarshalDexOfferCreation(meta)
	return &db.Transaction{
		ID: 42, Dex: db.DexBisq, Status: db.StatusDexFiatHasArrived,
		FiatAmount: 100, FiatCurrency: "EUR", PaymentMethod: "SEPA",
		TradeMode: "hedgeless_double_collateral", BTCRequiredLiquidity: 0.02, CexBitcoinAmount: 0.018,
		HubAddress: "bc1qpool", BTCPoolRefillStatus: "withdrawal_initiated", DexOfferCreation: raw,
		DexFiatArrival: validManualEvidence(),
	}
}

func TestReleaseHappyPath(t *testing.T) {
	store := newFakeStore(fiatArrivedTx())
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "txabc"}}
	w := NewWorker(store, rel)

	if err := w.release(context.Background(), 42); err != nil {
		t.Fatalf("release: %v", err)
	}
	if rel.calls != 1 {
		t.Fatalf("releaser calls = %d, want 1", rel.calls)
	}
	if rel.last.Exchange != "hodlhodl" || rel.last.ContractID != "C123" {
		t.Fatalf("release input = %+v", rel.last)
	}
	tx := store.snapshot()
	if tx.Status != db.StatusDexPositionReleased {
		t.Fatalf("status = %q, want DexPositionReleased", tx.Status)
	}
	if tx.DexBtcRelease.IsZero() {
		t.Fatal("DexBtcRelease not set")
	}
	var meta db.DexOfferMeta
	_ = json.Unmarshal(tx.DexOfferCreation, &meta)
	if meta.Execution["release_tx_id"] != "txabc" {
		t.Fatalf("release_tx_id not recorded: %v", meta.Execution["release_tx_id"])
	}
}

func TestReleaseIdempotentWhenAlreadyReleased(t *testing.T) {
	tx := fiatArrivedTx()
	tx.DexBtcRelease = time.Now().UTC() // already released
	store := newFakeStore(tx)
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{}}
	w := NewWorker(store, rel)

	if err := w.release(context.Background(), 42); err != nil {
		t.Fatalf("release: %v", err)
	}
	if rel.calls != 0 {
		t.Fatalf("releaser called %d times on already-released tx, want 0", rel.calls)
	}
	if store.updateCount() != 0 {
		t.Fatalf("store updated %d times, want 0", store.updateCount())
	}
}

func TestHedgelessReleaseReturnsDepositAfterPersistingRelease(t *testing.T) {
	tx := hedgelessBisqFiatArrivedTx()
	store := newFakeStore(tx)
	rel := &fakeReleaser{
		result:       &dexaccount.ReleaseResult{ReleaseTxID: "payout-tx"},
		returnResult: &dexaccount.SecurityDepositReturnResult{Method: "bisq_withdraw_funds", TxID: "deposit-tx"},
	}
	w := NewWorker(store, rel)

	if err := w.release(context.Background(), tx.ID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if rel.calls != 1 || rel.returnCalls != 1 {
		t.Fatalf("release/return calls = %d/%d, want 1/1", rel.calls, rel.returnCalls)
	}
	if rel.lastReturn.PoolAddress != "bc1qpool" || rel.lastReturn.Memo != "hedgeless-deposit-return-42" {
		t.Fatalf("return input = %+v", rel.lastReturn)
	}
	got := store.snapshot()
	if got.Status != db.StatusDexPositionReleased || got.DexBtcRelease.IsZero() {
		t.Fatalf("DEX release was not persisted before return completion: %+v", got)
	}
	if got.BTCPoolRefillStatus != "withdrawal_initiated" {
		t.Fatalf("deposit return overwrote in-flight refill status: %q", got.BTCPoolRefillStatus)
	}
	audit := readDepositReturnAudit(got)
	if audit.Status != "initiated" || audit.TxID != "deposit-tx" || math.Abs(audit.AmountBTC-0.002) > 1e-12 {
		t.Fatalf("deposit return audit = %+v", audit)
	}

	if err := w.release(context.Background(), tx.ID); err != nil {
		t.Fatalf("idempotent resume: %v", err)
	}
	if rel.calls != 1 || rel.returnCalls != 1 {
		t.Fatalf("idempotent release/return calls = %d/%d, want 1/1", rel.calls, rel.returnCalls)
	}
}

func TestHedgelessDepositReturnFailureNeedsReview(t *testing.T) {
	tx := hedgelessBisqFiatArrivedTx()
	store := newFakeStore(tx)
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{}, returnErr: fmt.Errorf("withdraw unavailable")}
	notifier := &recordingNotifier{}
	w := NewWorker(store, rel).WithAnomalyNotifier(notifier).WithMaxFailures(2)
	w.maxRetries = 1

	// First failed sweep must NOT prematurely park deposit return (gives Bisq time to confirm/sync).
	w.process(context.Background(), tx.ID)
	got := store.snapshot()
	if got.Status != db.StatusDexPositionReleased || got.BTCPoolRefillStatus != "withdrawal_initiated" {
		t.Fatalf("first failed sweep parked prematurely: %+v", got)
	}
	if notifier.count() != 0 {
		t.Fatalf("unexpected early alert count=%d", notifier.count())
	}

	// Reaching maxFailures parks the deposit return and alerts the operator.
	w.process(context.Background(), tx.ID)
	got = store.snapshot()
	if got.Status != db.StatusDexPositionReleased || got.BTCPoolRefillStatus != "needs_review" {
		t.Fatalf("failed return row = %+v", got)
	}
	if audit := readDepositReturnAudit(got); audit.Status != "needs_review" || audit.LastError == "" {
		t.Fatalf("deposit return audit = %+v", audit)
	}
	if notifier.count() != 1 {
		t.Fatalf("deposit return park alerts = %d, want 1", notifier.count())
	}
}

func TestBisqAwaitingBuyerPaymentStartedRetriesWithoutParking(t *testing.T) {
	meta := db.DexOfferMeta{Execution: map[string]any{"exchange": "bisq", "trade_id": "B999"}}
	raw, _ := db.MarshalDexOfferCreation(meta)
	tx := &db.Transaction{ID: 99, Dex: db.DexBisq, Status: db.StatusDexFiatHasArrived, DexOfferCreation: raw, DexFiatArrival: validManualEvidence()}
	store := newFakeStore(tx)
	rel := &fakeReleaser{err: fmt.Errorf("%w (phase=DEPOSIT_CONFIRMED)", dexaccount.ErrBisqAwaitingBuyerPaymentStarted)}
	w := NewWorker(store, rel).WithMaxFailures(3)
	w.maxRetries = 1

	// First attempt returns awaiting-buyer-payment-started: must NOT park or retain ReleaseIntent.
	w.process(context.Background(), tx.ID)
	got := store.snapshot()
	if got.Status != db.StatusDexFiatHasArrived {
		t.Fatalf("status = %q, want DexFiatHasArrived (should retry, not park)", got.Status)
	}
	parsed, _ := db.ParseDexOfferCreation(got.DexOfferCreation)
	if parsed.ReleaseIntent != nil {
		t.Fatalf("ReleaseIntent was not cleared when ConfirmPaymentReceived was never called: %+v", parsed.ReleaseIntent)
	}

	// Buyer clicks Payment Started -> next sweep releases cleanly.
	rel.err = nil
	rel.result = &dexaccount.ReleaseResult{ReleaseTxID: "bisq-payout-1"}
	w.process(context.Background(), tx.ID)
	got = store.snapshot()
	if got.Status != db.StatusDexPositionReleased {
		t.Fatalf("status after buyer marked payment started = %q, want DexPositionReleased", got.Status)
	}
}

func TestReleaseRejectsWrongStatus(t *testing.T) {
	tx := fiatArrivedTx()
	tx.Status = db.StatusDexPositionTaken // fiat not arrived yet
	store := newFakeStore(tx)
	rel := &fakeReleaser{}
	w := NewWorker(store, rel)

	if err := w.release(context.Background(), 42); err == nil {
		t.Fatal("expected error for non-releasable status, got nil")
	}
	if rel.calls != 0 {
		t.Fatalf("releaser called on wrong-status tx")
	}
}

func TestEnqueueAndRunReleases(t *testing.T) {
	store := newFakeStore(fiatArrivedTx())
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "tx1"}}
	w := NewWorker(store, rel)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("worker did not exit after cancel")
		}
	})

	if !w.Enqueue(42) {
		t.Fatal("enqueue returned false")
	}
	// Wait for the worker to signal the update instead of polling the
	// unsynchronized store field.
	timeout := time.After(2 * time.Second)
	for {
		select {
		case <-store.updated:
			if tx := store.snapshot(); tx.Status == db.StatusDexPositionReleased {
				return
			}
		case <-timeout:
			t.Fatal("worker did not release the enqueued transaction in time")
		}
	}
}

func (f *fakeReleaser) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// sweepStore adds the release-pending listing the sweep needs.
type sweepStore struct {
	*fakeStore
	listed chan struct{}
}

func (s *sweepStore) ListReleasePendingTransactionIDs(context.Context) ([]uint, error) {
	defer func() {
		select {
		case s.listed <- struct{}{}:
		default:
		}
	}()
	tx := s.snapshot()
	if tx == nil || tx.TransactionComplete || tx.Status != db.StatusDexFiatHasArrived {
		return nil, nil
	}
	return []uint{tx.ID}, nil
}

type recordingNotifier struct {
	mu      sync.Mutex
	alerts  []string
	tradeID string
}

func (n *recordingNotifier) NotifyAnomaly(_ context.Context, exchange, tradeID, reason, detail string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.alerts = append(n.alerts, exchange+": "+reason+": "+detail)
	n.tradeID = tradeID
	return nil
}

func (n *recordingNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.alerts)
}

func runWorker(t *testing.T, w *Worker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("worker did not exit after cancel")
		}
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A DexFiatHasArrived row that existed before the worker started (lost webhook or taker
// restart) is released by the start-up sweep without any Enqueue call.
func TestStartupSweepReleasesPreExistingFiatArrivedRow(t *testing.T) {
	store := &sweepStore{fakeStore: newFakeStore(fiatArrivedTx()), listed: make(chan struct{}, 16)}
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "tx-sweep"}}
	w := NewWorker(store, rel).WithSweepInterval(time.Hour)
	if w.lister == nil {
		t.Fatal("worker did not detect the pending lister")
	}
	runWorker(t, w)

	waitFor(t, "sweep release", func() bool { return store.snapshot().Status == db.StatusDexPositionReleased })
	if got := rel.callCount(); got != 1 {
		t.Fatalf("releaser calls = %d, want 1", got)
	}
}

// The ticker re-sweeps, so a row that turns DexFiatHasArrived after start-up is
// picked up without a webhook.
func TestPeriodicSweepPicksUpLaterRow(t *testing.T) {
	tx := fiatArrivedTx()
	tx.Status = db.StatusDexPositionTaken
	store := &sweepStore{fakeStore: newFakeStore(tx), listed: make(chan struct{}, 16)}
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{}}
	w := NewWorker(store, rel)
	w.sweepInterval = 20 * time.Millisecond
	runWorker(t, w)

	<-store.listed // start-up sweep found nothing
	store.mu.Lock()
	store.tx.Status = db.StatusDexFiatHasArrived
	store.mu.Unlock()

	waitFor(t, "periodic sweep release", func() bool { return store.snapshot().Status == db.StatusDexPositionReleased })
	if got := rel.callCount(); got != 1 {
		t.Fatalf("releaser calls = %d, want 1", got)
	}
}

// Enqueue dedupes ids that are already queued, and a second job for an already-released
// row is a no-op, so a double enqueue (webhook + sweep, or a repeated webhook) never
// releases twice.
func TestDuplicateEnqueueReleasesOnce(t *testing.T) {
	store := newFakeStore(fiatArrivedTx())
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "tx1"}}
	w := NewWorker(store, rel)

	if !w.Enqueue(42) || !w.Enqueue(42) {
		t.Fatal("enqueue returned false")
	}
	if got := len(w.jobs); got != 1 {
		t.Fatalf("queued jobs = %d, want 1 (deduped)", got)
	}
	runWorker(t, w)
	waitFor(t, "release", func() bool { return store.snapshot().Status == db.StatusDexPositionReleased })
	waitFor(t, "in-flight cleared", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.pending) == 0
	})

	// Enqueue again after completion (e.g. a late webhook): the job runs but must not
	// release a second time.
	updates := store.updateCount()
	if !w.Enqueue(42) {
		t.Fatal("re-enqueue returned false")
	}
	waitFor(t, "second job drained", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.pending) == 0 && len(w.jobs) == 0
	})
	if got := rel.callCount(); got != 1 {
		t.Fatalf("releaser calls = %d, want 1", got)
	}
	if store.updateCount() != updates {
		t.Fatal("second job rewrote the released row")
	}
}

// After an ambiguous submission the worker parks the trade for review, alerts
// once, and later sweeps no longer pick it up.
func TestParkAfterAmbiguousRelease(t *testing.T) {
	store := &sweepStore{fakeStore: newFakeStore(fiatArrivedTx()), listed: make(chan struct{}, 64)}
	rel := &fakeReleaser{err: fmt.Errorf("venue down")}
	notifier := &recordingNotifier{}
	w := NewWorker(store, rel).WithAnomalyNotifier(notifier).WithMaxFailures(3)
	w.maxRetries = 1
	w.sweepInterval = 10 * time.Millisecond
	runWorker(t, w)

	waitFor(t, "needs review", func() bool { return store.snapshot().Status == db.StatusTransactionNeedsReview })
	waitFor(t, "alert", func() bool { return notifier.count() == 1 })
	got := store.snapshot()
	if got.StatusReason == nil || !got.DexBtcRelease.IsZero() {
		t.Fatalf("parked row = %+v", got)
	}
	if calls := rel.callCount(); calls != 1 {
		t.Fatalf("releaser calls = %d, want 1", calls)
	}
	if notifier.tradeID != "C123" {
		t.Fatalf("alert trade id = %q", notifier.tradeID)
	}

	// Further sweeps skip the parked row.
	for drained := false; !drained; {
		select {
		case <-store.listed:
		default:
			drained = true
		}
	}
	for i := 0; i < 3; i++ {
		<-store.listed
	}
	if calls := rel.callCount(); calls != 1 {
		t.Fatalf("releaser called after give-up: %d", calls)
	}
	if notifier.count() != 1 {
		t.Fatalf("alerts = %d, want 1", notifier.count())
	}
}

// A success resets the failure streak, so only consecutive failures count.
func TestSuccessResetsFailureCount(t *testing.T) {
	store := &failingReleaseStore{fakeStore: newFakeStore(fiatArrivedTx()), first: true, failIntent: true}
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "txabc"}}
	w := NewWorker(store, rel).WithMaxFailures(2)
	w.maxRetries = 1

	w.process(context.Background(), 42)
	if w.failures[42] != 1 {
		t.Fatalf("failures = %d, want 1", w.failures[42])
	}
	if rel.callCount() != 0 {
		t.Fatal("release before intent was durable")
	}
	w.process(context.Background(), 42)
	if _, ok := w.failures[42]; ok {
		t.Fatal("success did not reset the failure count")
	}
	if store.snapshot().Status != db.StatusDexPositionReleased {
		t.Fatal("row not released")
	}
}

func (*fakeStore) LockExecution(context.Context) (func(), error) { return func() {}, nil }

func TestAwaitingBuyerDoesNotCountTowardMaxFailuresUntil24h(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	tx := fiatArrivedTx()
	tx.UpdatedAt = now
	store := newFakeStore(tx)
	rel := &fakeReleaser{err: dexaccount.ErrBisqAwaitingBuyerPaymentStarted}
	notifier := &recordingNotifier{}
	w := NewWorker(store, rel).WithAnomalyNotifier(notifier).WithMaxFailures(2)
	w.maxRetries = 3
	w.now = func() time.Time { return now }

	// Run 6 sweeps over 1 hour — far past maxFailures=2 — must NOT park.
	for i := 0; i < 6; i++ {
		now = now.Add(10 * time.Minute)
		w.process(context.Background(), tx.ID)
		if got := store.snapshot(); got.Status != db.StatusDexFiatHasArrived {
			t.Fatalf("sweep %d prematurely changed status to %q", i, got.Status)
		}
		if w.failures[tx.ID] != 0 {
			t.Fatalf("sweep %d incremented fatal failures to %d", i, w.failures[tx.ID])
		}
	}
	if notifier.count() != 0 {
		t.Fatalf("unexpected alerts while waiting for buyer: %d", notifier.count())
	}

	// Restart and rewrite UpdatedAt as production does on each sweep.
	w = NewWorker(store, rel).WithAnomalyNotifier(notifier)
	w.now = func() time.Time { return now }
	row := store.snapshot()
	row.UpdatedAt = now.Add(24 * time.Hour)
	if err := store.UpdateTransaction(row); err != nil {
		t.Fatal(err)
	}
	before := rel.callCount()
	defer func() {
		if rel.callCount() != before {
			t.Fatal("retried release after deadline")
		}
	}()
	// Past 24h, it parks for review once and alerts.
	now = now.Add(24 * time.Hour)
	w.process(context.Background(), tx.ID)
	if got := store.snapshot(); got.Status != db.StatusTransactionNeedsReview {
		t.Fatalf("after 24h status = %q, want TransactionNeedsReview", got.Status)
	}
	if notifier.count() != 1 {
		t.Fatalf("alerts after 24h = %d, want 1", notifier.count())
	}
}

// Exercise the real optimistic version update. Each sweep writes an intent and
// then clears it, so UpdatedAt alone cannot measure the buyer wait.
func TestBuyerDeadlineSurvivesPostgresWritesAndRestarts(t *testing.T) {
	database := testdb.Open(t)
	if err := database.AutoMigrate(&db.Transaction{}); err != nil {
		t.Fatal(err)
	}
	tx := fiatArrivedTx()
	if err := database.Exec(`CREATE TABLE accounts(id bigint, is_active boolean);
 CREATE TABLE payment_methods(name text,account_id bigint,is_active boolean);
 INSERT INTO accounts VALUES(1,true); INSERT INTO payment_methods VALUES('SEPA',1,true)`).Error; err != nil {
		t.Fatal(err)
	}
	meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
	meta.TradeflowOrder = json.RawMessage(`{"fiat_account_id":1}`)
	tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
	if err := database.Create(tx).Error; err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC()
	rel := &fakeReleaser{err: dexaccount.ErrHodlHodlAwaitingBuyerPaid}
	for _, elapsed := range []time.Duration{0, 13 * time.Hour, 26 * time.Hour} {
		repo := db.NewTransactionRepository(database)
		worker := NewWorker(repo, rel)
		worker.now = func() time.Time { return start.Add(elapsed) }
		worker.process(context.Background(), tx.ID)
		row, err := repo.GetTransaction(tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
		if err != nil || meta.ReleaseIntent != nil || meta.AwaitingBuyerSince == nil || !meta.AwaitingBuyerSince.Equal(start) || !row.UpdatedAt.After(tx.UpdatedAt) {
			t.Fatalf("elapsed=%s start=%v updated=%v err=%v", elapsed, meta.AwaitingBuyerSince, row.UpdatedAt, err)
		}
		if (row.Status == db.StatusTransactionNeedsReview) != (elapsed >= 24*time.Hour) {
			t.Fatalf("elapsed=%s status=%s", elapsed, row.Status)
		}
	}
	if rel.callCount() != 2 {
		t.Fatalf("release requests=%d", rel.callCount())
	}
}
func TestAuditReturn(t *testing.T) {
	tx := hedgelessBisqFiatArrivedTx()
	tx.BTCPoolRefillStatus = "needs_review"
	store := newFakeStore(tx)
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "payout"}, returnErr: fmt.Errorf("temporary outage")}
	w := NewWorker(store, rel)
	if err := w.release(t.Context(), tx.ID); err == nil {
		t.Fatal("expected outage")
	}
	rel.returnErr = nil
	rel.returnResult = &dexaccount.SecurityDepositReturnResult{Method: "bisq_withdraw_funds", TxID: "deposit"}
	err := w.release(t.Context(), tx.ID)
	audit := readDepositReturnAudit(store.snapshot())
	if err != nil || !rel.lastReturn.LookupOnly || rel.calls != 1 || rel.returnCalls != 2 || audit.Status != "initiated" || audit.TxID != "deposit" {
		t.Fatalf("retry returned success, return calls=%d, status=%s, last error=%s", rel.returnCalls, audit.Status, audit.LastError)
	}
}

func TestAuditDepositAccounting(t *testing.T) {
	tx := hedgelessBisqFiatArrivedTx()
	// 1,000,000 principal + 150,000 deposit + 8,000 taker + 2,000 mining.
	tx.CexBitcoinAmount, tx.BTCRequiredLiquidity = .01, .0116
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		t.Fatal(err)
	}
	meta.BisqExecution = &db.BisqExecutionPlan{Version: db.BisqExecutionVersion, TradeAmountSats: 1000000, SecurityDepositSats: 150000, TakerFeeSats: 8000, MiningFeeSats: 2000, TotalToPaySats: 1160000}
	tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta)
	if err != nil {
		t.Fatal(err)
	}
	got := hedgelessSecurityDepositBTC(tx)
	if got < .001499995 || got > .001500005 {
		t.Fatalf("refundable deposit=150000 sats, calculated %.0f sats", got*1e8)
	}
}

func TestEasyRestartAfterFiatConfirmation(t *testing.T) {
	tx := fiatArrivedTx()
	tx.Dex = db.DexBisq2
	tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(db.DexOfferMeta{Execution: map[string]any{"exchange": "bisq2", "trade_id": "t1"}, ResolvedRoute: &db.ResolvedRoute{BTCAmount: 0.01}})
	store := newFakeStore(tx)
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{}}
	w := NewWorker(store, rel)
	w.DeliverBisqEasy = func(context.Context, *db.Transaction) error { return context.DeadlineExceeded }
	if err := w.release(t.Context(), 42); !errors.Is(err, context.DeadlineExceeded) || rel.calls != 1 || store.snapshot().Status != db.StatusDexFiatHasArrived {
		t.Fatalf("interrupted delivery: %v", err)
	}
	restarted := NewWorker(store, rel)
	restarted.DeliverBisqEasy = func(_ context.Context, tx *db.Transaction) error {
		meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil || meta.Execution["bisq2_fiat_confirmed"] != "t1" {
			t.Fatal("missing confirmation")
		}
		meta.Execution["bisq2_delivery_proof"] = "sent"
		meta.Execution["deposit_address"] = "buyer"
		tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
		tx.CexToDexWithdrawalTxDetails = json.RawMessage(`{"txid":"sent","payment_method":"onchain","amount_sat":1000000,"deposit_address":"buyer"}`)
		return store.UpdateTransaction(tx)
	}
	if err := restarted.release(t.Context(), 42); err != nil || rel.calls != 1 || store.snapshot().Status != db.StatusDexPositionReleased {
		t.Fatalf("resumed release: %v, confirmations=%d", err, rel.calls)
	}
}

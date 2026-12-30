package bisqexec

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/tradeflow"
)

type durableFake struct {
	firstSpendErr error
	*fakeStore
	mu      sync.Mutex
	runs    map[uint]*db.BisqExecutionRun
	actions map[uint][]db.BisqAction
	leases  map[uint]db.BisqLease
	fence   int64
	unspent bool
}

func newDurableFake() *durableFake {
	return &durableFake{fakeStore: newFakeStore(), runs: map[uint]*db.BisqExecutionRun{}, actions: map[uint][]db.BisqAction{}, leases: map[uint]db.BisqLease{}}
}
func (f *durableFake) AcceptBisqQuote(ctx context.Context, id, key string, build func(*db.BisqExecutionQuote, time.Time) (*db.Transaction, error)) (*db.Transaction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.runs {
		if r.QuoteID == id || r.RequestKey == key {
			if r.QuoteID != id || r.RequestKey != key {
				return nil, db.ErrBisqConflict
			}
			return f.GetTransaction(r.TransactionID)
		}
	}
	q, err := f.GetBisqExecutionQuote(ctx, id)
	if err != nil {
		return nil, err
	}
	if !time.Now().Before(q.ExpiresAt) {
		return nil, db.ErrBisqExpired
	}
	tx, err := build(q, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if err = f.CreateTransaction(tx); err != nil {
		return nil, err
	}
	now := time.Now()
	q.TransactionID = &tx.ID
	q.IdempotencyKey = &key
	q.AcceptedAt = &now
	_ = f.UpdateBisqExecutionQuote(ctx, q)
	f.runs[tx.ID] = &db.BisqExecutionRun{TransactionID: tx.ID, QuoteID: id, RequestKey: key, Version: 2, Stage: db.BisqStageAccepted, DeadlineAt: now.Add(30 * time.Minute)}
	return tx, nil
}
func (f *durableFake) ClaimBisqRun(_ context.Context, id uint, owner string) (*db.BisqLease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if l, ok := f.leases[id]; ok && l.LeaseUntil.After(time.Now()) {
		return nil, db.ErrBisqLeaseLost
	}
	f.fence++
	l := db.BisqLease{TransactionID: id, Owner: owner, Fence: f.fence, LeaseUntil: time.Now().Add(2 * time.Minute)}
	f.leases[id] = l
	return &l, nil
}
func (f *durableFake) RenewBisqLease(_ context.Context, l db.BisqLease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leases[l.TransactionID].Owner != l.Owner {
		return db.ErrBisqLeaseLost
	}
	return nil
}
func (f *durableFake) ReleaseBisqLease(_ context.Context, l db.BisqLease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leases[l.TransactionID].Owner == l.Owner {
		delete(f.leases, l.TransactionID)
	}
	return nil
}
func (f *durableFake) BeginBisqAction(_ context.Context, l db.BisqLease, a db.BisqAction) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leases[l.TransactionID].Owner != l.Owner {
		return false, db.ErrBisqLeaseLost
	}
	for _, old := range f.actions[l.TransactionID] {
		if old.Kind == a.Kind {
			return false, nil
		}
	}
	a.State = "intent"
	f.actions[l.TransactionID] = append(f.actions[l.TransactionID], a)
	return true, nil
}
func (f *durableFake) CompleteBisqAction(_ context.Context, l db.BisqLease, kind string, raw json.RawMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leases[l.TransactionID].Owner != l.Owner {
		return db.ErrBisqLeaseLost
	}
	for i := range f.actions[l.TransactionID] {
		if f.actions[l.TransactionID][i].Kind == kind {
			f.actions[l.TransactionID][i].State = "confirmed"
			f.actions[l.TransactionID][i].Receipt = raw
			return nil
		}
	}
	return errors.New("missing action")
}
func (f *durableFake) GetBisqRun(_ context.Context, id uint) (*db.BisqExecutionRun, []db.BisqAction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.runs[id]
	if r == nil {
		return nil, nil, errors.New("legacy row")
	}
	cp := *r
	return &cp, append([]db.BisqAction(nil), f.actions[id]...), nil
}
func (f *durableFake) ListBisqRuns(context.Context) ([]db.BisqExecutionRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []db.BisqExecutionRun
	for _, r := range f.runs {
		out = append(out, *r)
	}
	return out, nil
}
func (f *durableFake) ParkBisqRun(_ context.Context, l db.BisqLease, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs[l.TransactionID].Stage = db.BisqStageReviewRequired
	f.runs[l.TransactionID].ReviewReason = reason
	return nil
}
func (f *durableFake) AbortUnspentBisqSpot(ctx context.Context, l db.BisqLease, reason string) error {
	f.unspent = true
	return f.ParkBisqRun(ctx, l, "unused: "+reason)
}
func (f *durableFake) FinishBisqRun(_ context.Context, l db.BisqLease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs[l.TransactionID].Stage = db.BisqStageTaken
	return nil
}

func (r *recordingRunner) BisqReady(context.Context, tradeflow.Order) error { return nil }
func (r *recordingRunner) NextBisqStep(_ context.Context, o tradeflow.Order, a []db.BisqAction) (*tradeflow.BisqStep, error) {
	if len(a) > 0 && a[0].State == "confirmed" {
		return nil, nil
	}
	return &tradeflow.BisqStep{Kind: "take", Request: json.RawMessage(`{}`), Perform: func(ctx context.Context, key string) (json.RawMessage, error) {
		r.orders = append(r.orders, o)
		return json.RawMessage(`{"trade_id":"t1","fiat_amount":550}`), nil
	}}, nil
}

type crashDriver struct {
	*recordingRunner
	calls     int
	reconcile int
	waiting   bool
}

func (d *crashDriver) NextBisqStep(_ context.Context, o tradeflow.Order, a []db.BisqAction) (*tradeflow.BisqStep, error) {
	if len(a) > 0 && a[0].State == "confirmed" {
		return nil, nil
	}
	return &tradeflow.BisqStep{Kind: "take", Request: json.RawMessage(`{}`), Perform: func(context.Context, string) (json.RawMessage, error) {
		d.calls++
		return nil, errors.New("reply lost after venue accepted")
	}, Reconcile: func(context.Context, db.BisqAction) (json.RawMessage, error) {
		d.reconcile++
		if d.waiting {
			return nil, tradeflow.ErrBisqWaiting
		}
		return json.RawMessage(`{"trade_id":"t1","fiat_amount":550}`), nil
	}}, nil
}

func seededRun(t *testing.T, store *durableFake) uint {
	t.Helper()
	plan := &db.BisqExecutionPlan{Version: 2, DeadlineAt: time.Now().Add(time.Hour)}
	order, _ := json.Marshal(tradeflow.Order{Dex: "bisq", BisqPlan: plan})
	raw, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{BisqExecution: plan, TradeflowOrder: order})
	tx := &db.Transaction{Status: db.StatusCexTradeflowStarted, DexOfferCreation: raw}
	_ = store.CreateTransaction(tx)
	store.runs[tx.ID] = &db.BisqExecutionRun{Version: 2, TransactionID: tx.ID, DeadlineAt: plan.DeadlineAt, Stage: db.BisqStageAccepted}
	return tx.ID
}
func TestLostReplyIsReconciledWithoutRepeatingAction(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	driver := &crashDriver{recordingRunner: &recordingRunner{}, waiting: true}
	svc := New(nil, store, nil, driver).WithEnabled(true)
	svc.Execute(context.Background(), id)
	svc.Execute(context.Background(), id)
	if driver.calls != 1 || driver.reconcile != 1 {
		t.Fatalf("calls=%d reconcile=%d", driver.calls, driver.reconcile)
	}
	driver.waiting = false
	svc.Execute(context.Background(), id)
	if driver.calls != 1 || store.runs[id].Stage != db.BisqStageTaken {
		t.Fatal("did not reconcile recorded action")
	}
}
func TestExpiredRunReconcilesButDoesNotStartNewAction(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	driver := &crashDriver{recordingRunner: &recordingRunner{}}
	svc := New(nil, store, nil, driver).WithEnabled(true)
	svc.Execute(context.Background(), id)
	store.runs[id].DeadlineAt = time.Now().Add(-time.Minute)
	svc.Execute(context.Background(), id)
	if driver.calls != 1 || driver.reconcile != 1 {
		t.Fatal("expired pending intent was repeated or not reconciled")
	}
}
func TestDisabledExecutorDoesNotSpend(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	driver := &recordingRunner{}
	New(nil, store, nil, driver).Execute(context.Background(), id)
	if len(driver.orders) != 0 {
		t.Fatal("disabled executor moved money")
	}
}
func TestSameTransactionCannotClaimTwice(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	l, err := store.ClaimBisqRun(context.Background(), id, "first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.ClaimBisqRun(context.Background(), id, "second"); !errors.Is(err, db.ErrBisqLeaseLost) {
		t.Fatal("concurrent ownership allowed")
	}
	_ = store.ReleaseBisqLease(context.Background(), db.BisqLease{TransactionID: id, Owner: "stale"})
	if err = store.RenewBisqLease(context.Background(), *l); err != nil {
		t.Fatal("stale owner released current claim")
	}
}

func TestExpiredRunWithoutIntentDoesNotPerform(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	store.runs[id].DeadlineAt = time.Now().Add(-time.Second)
	driver := &crashDriver{recordingRunner: &recordingRunner{}}
	New(nil, store, nil, driver).WithEnabled(true).Execute(context.Background(), id)
	if driver.calls != 0 || store.runs[id].Stage != db.BisqStageReviewRequired || len(store.actions[id]) != 0 {
		t.Fatal("expired unspent run was not parked before intent")
	}
}

func TestChangedIntentIsParkedWithoutReconciliation(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	store.actions[id] = []db.BisqAction{{TransactionID: id, Kind: "take", State: "intent", Request: json.RawMessage(`{"amount":1}`)}}
	driver := &crashDriver{recordingRunner: &recordingRunner{}}
	New(nil, store, nil, driver).WithEnabled(true).Execute(context.Background(), id)
	if driver.calls != 0 || driver.reconcile != 0 || store.runs[id].Stage != db.BisqStageReviewRequired {
		t.Fatal("changed action request was used")
	}
}

func TestSameRequestPreservesExactIntegers(t *testing.T) {
	if sameRequest(json.RawMessage(`{"sats":9007199254740992}`), json.RawMessage(`{"sats":9007199254740993}`)) {
		t.Fatal("distinct integers became equal through float rounding")
	}
	if !sameRequest(json.RawMessage(`{"a":1,"b":2}`), json.RawMessage(`{ "b":2, "a":1 }`)) {
		t.Fatal("JSON key order incorrectly changes immutable request")
	}
}

type blockingDriver struct {
	*recordingRunner
	entered chan struct{}
	finish  chan struct{}
	calls   atomic.Int32
}

func (d *blockingDriver) NextBisqStep(_ context.Context, _ tradeflow.Order, actions []db.BisqAction) (*tradeflow.BisqStep, error) {
	if len(actions) > 0 && actions[0].State == "confirmed" {
		return nil, nil
	}
	return &tradeflow.BisqStep{Kind: "take", Request: json.RawMessage(`{}`), Perform: func(ctx context.Context, _ string) (json.RawMessage, error) {
		if d.calls.Add(1) == 1 {
			close(d.entered)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.finish:
			return json.RawMessage(`{"trade_id":"once","fiat_amount":550}`), nil
		}
	}}, nil
}

func TestConcurrentExecutorsDoNotShareAnActiveLease(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	driver := &blockingDriver{recordingRunner: &recordingRunner{}, entered: make(chan struct{}), finish: make(chan struct{})}
	svc := New(nil, store, nil, driver).WithEnabled(true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { svc.Execute(ctx, id); close(done) }()
	select {
	case <-driver.entered:
	case <-ctx.Done():
		t.Fatal("first worker did not enter action")
	}
	svc.Execute(ctx, id)
	close(driver.finish)
	<-done
	if driver.calls.Load() != 1 {
		t.Fatal("concurrent worker submitted the same financial action")
	}
}

type lockTrackingDurableFake struct {
	*durableFake
	lockErr      error
	lockHeld     bool
	lockAcquires int
}

func (f *lockTrackingDurableFake) LockExecution(context.Context) (func(), error) {
	if f.lockErr != nil {
		return nil, f.lockErr
	}
	f.lockHeld = true
	f.lockAcquires++
	return func() { f.lockHeld = false }, nil
}

type fakeBisqAnomaly struct {
	calls int
	last  string
}

func (a *fakeBisqAnomaly) Enabled() bool { return true }
func (a *fakeBisqAnomaly) NotifyAnomaly(_ context.Context, _, _, _, detail string) error {
	a.calls++
	a.last = detail
	return nil
}

type postTakeRefillDriver struct {
	*recordingRunner
	performSawLock bool
	store          *lockTrackingDurableFake
	refillCalls    int
}

func (d *postTakeRefillDriver) NextBisqStep(_ context.Context, _ tradeflow.Order, actions []db.BisqAction) (*tradeflow.BisqStep, error) {
	has := func(kind string) bool {
		for _, a := range actions {
			if a.Kind == kind && a.State == "confirmed" {
				return true
			}
		}
		return false
	}
	if !has("take") {
		return &tradeflow.BisqStep{Kind: "take", Request: json.RawMessage(`{}`), Perform: func(context.Context, string) (json.RawMessage, error) {
			d.performSawLock = d.store.lockHeld
			return json.RawMessage(`{"trade_id":"t-lock","fiat_amount":500}`), nil
		}}, nil
	}
	if !has("refill_pool") {
		return &tradeflow.BisqStep{Kind: "refill_pool", Request: json.RawMessage(`{}`), Perform: func(context.Context, string) (json.RawMessage, error) {
			d.refillCalls++
			return json.RawMessage(`{"status":"withdrawal_initiated"}`), nil
		}}, nil
	}
	return nil, nil
}

func TestExecuteDurableLocksFinancialStepsYieldsWhenBusyAndAllowsPostTakeRefill(t *testing.T) {
	base := newDurableFake()
	store := &lockTrackingDurableFake{durableFake: base}
	id := seededRun(t, base)
	driver := &postTakeRefillDriver{recordingRunner: &recordingRunner{}, store: store}
	alerts := &fakeBisqAnomaly{}
	svc := New(nil, store, nil, driver).WithEnabled(true).WithAnomalyNotifier(alerts)

	onTaken := 0
	svc.OnTaken = func(_ context.Context, txID uint) {
		onTaken++
		if txID != id || !store.lockHeld || base.runs[id].Stage != db.BisqStageTaken {
			t.Fatal("take callback before durable finish or outside lock")
		}
	}
	// When LockExecution returns ErrExecutionBusy, executeDurable yields without parking.
	store.lockErr = db.ErrExecutionBusy
	svc.Execute(context.Background(), id)
	if base.runs[id].Stage != db.BisqStageAccepted || alerts.calls != 0 {
		t.Fatalf("busy lock parked run: stage=%s alerts=%d", base.runs[id].Stage, alerts.calls)
	}

	// Expire deadline right after take is already confirmed: refill_pool + FinishBisqRun must still finish.
	store.lockErr = nil
	base.actions[id] = []db.BisqAction{{TransactionID: id, Kind: "take", State: "confirmed", Receipt: json.RawMessage(`{"trade_id":"t-1","fiat_amount":500}`)}}
	base.runs[id].DeadlineAt = time.Now().Add(-time.Minute)
	svc.Execute(context.Background(), id)
	if onTaken != 1 || driver.refillCalls != 1 || base.runs[id].Stage != db.BisqStageTaken || store.lockAcquires == 0 {
		t.Fatalf("post-take refill after deadline failed: refill=%d stage=%s locks=%d", driver.refillCalls, base.runs[id].Stage, store.lockAcquires)
	}

	// Parking a run fires the anomaly alert.
	id2 := seededRun(t, base)
	base.runs[id2].DeadlineAt = time.Now().Add(-time.Minute)
	svc.Execute(context.Background(), id2)
	if base.runs[id2].Stage != db.BisqStageReviewRequired || alerts.calls != 1 {
		t.Fatalf("park alert: stage=%s alerts=%d", base.runs[id2].Stage, alerts.calls)
	}
}

type transientReconcileDriver struct {
	*recordingRunner
	kind           string
	performErr     error
	reconcileCalls int
	reconcileErr   error
}

func (d *transientReconcileDriver) NextBisqStep(_ context.Context, _ tradeflow.Order, actions []db.BisqAction) (*tradeflow.BisqStep, error) {
	kind := d.kind
	if kind == "" {
		kind = "spot_buy"
	}
	for _, a := range actions {
		if a.Kind == kind && a.State == "confirmed" {
			return nil, nil
		}
	}
	return &tradeflow.BisqStep{
		Kind:    kind,
		Request: json.RawMessage(`{"amount":0.01}`),
		Perform: func(context.Context, string) (json.RawMessage, error) {
			if d.performErr != nil {
				return nil, d.performErr
			}
			return nil, errors.New("timeout")
		},
		Reconcile: func(context.Context, db.BisqAction) (json.RawMessage, error) {
			d.reconcileCalls++
			if d.reconcileErr != nil {
				return nil, d.reconcileErr
			}
			return json.RawMessage(`{"order_id":"ord-1"}`), nil
		},
	}, nil
}

func TestOnlyProvenEmptyBisqSpotRetiresAdmission(t *testing.T) {
	for _, cause := range []error{cexaccount.ErrSpotNotSubmitted, cexaccount.ErrSpotNotFilled, context.DeadlineExceeded} {
		empty := !errors.Is(cause, context.DeadlineExceeded)
		for name, seed := range map[string][]db.BisqAction{
			"perform":   nil,
			"reconcile": {{Kind: "spot_buy", State: "intent", Request: json.RawMessage(`{"amount":0.01}`)}},
		} {
			store := newDurableFake()
			id := seededRun(t, store)
			for _, action := range seed {
				action.TransactionID = id
				store.actions[id] = append(store.actions[id], action)
			}
			driver := &transientReconcileDriver{recordingRunner: &recordingRunner{}, performErr: cause, reconcileErr: cause}
			New(nil, store, nil, driver).WithEnabled(true).Execute(context.Background(), id)
			if (store.runs[id].Stage == db.BisqStageReviewRequired) != empty || len(store.actions[id]) != 1 {
				t.Fatalf("%s cause=%v stage=%s", name, cause, store.runs[id].Stage)
			}
			if store.unspent != empty {
				t.Fatalf("%s cause=%v retired=%t", name, cause, store.unspent)
			}
		}
	}
}

func TestReconciliationWaitAtDeadlineParksOnce(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	store.actions[id] = []db.BisqAction{{TransactionID: id, Kind: "open_hedge", State: "intent", Request: json.RawMessage(`{"amount":0.01}`)}}
	driver := &transientReconcileDriver{recordingRunner: &recordingRunner{}, kind: "open_hedge", reconcileErr: tradeflow.ErrBisqWaiting}
	alerts := &fakeBisqAnomaly{}
	now := store.runs[id].DeadlineAt.Add(-time.Second)
	svc := New(nil, store, nil, driver).WithEnabled(true).WithAnomalyNotifier(alerts).WithNow(func() time.Time { return now })
	svc.Execute(context.Background(), id)
	if alerts.calls != 0 {
		t.Fatal("parked too early")
	}
	now = store.runs[id].DeadlineAt
	svc.Execute(context.Background(), id)
	svc.Execute(context.Background(), id)
	if alerts.calls != 1 || driver.reconcileCalls != 2 || store.runs[id].Stage != db.BisqStageReviewRequired {
		t.Fatal("expired intent did not park once")
	}
}

func TestExecuteDurableRetriesTransientReconcileErrorWithoutParking(t *testing.T) {
	base := newDurableFake()
	id := seededRun(t, base)
	base.actions[id] = []db.BisqAction{{
		TransactionID: id, Kind: "spot_buy", State: "intent",
		Request: json.RawMessage(`{"amount":0.01}`),
	}}
	driver := &transientReconcileDriver{
		recordingRunner: &recordingRunner{},
		reconcileErr:    context.DeadlineExceeded,
	}
	alerts := &fakeBisqAnomaly{}
	svc := New(nil, base, nil, driver).WithEnabled(true).WithAnomalyNotifier(alerts)

	// Transient timeout before deadline must NOT park the run.
	svc.Execute(context.Background(), id)
	if driver.reconcileCalls != 1 || base.runs[id].Stage != db.BisqStageAccepted || alerts.calls != 0 {
		t.Fatalf("transient reconcile parked run: calls=%d stage=%s alerts=%d", driver.reconcileCalls, base.runs[id].Stage, alerts.calls)
	}

	// Next tick succeeds cleanly and completes the run.
	driver.reconcileErr = nil
	svc.Execute(context.Background(), id)
	if driver.reconcileCalls != 2 || base.runs[id].Stage != db.BisqStageTaken {
		t.Fatalf("follow-up reconcile failed: calls=%d stage=%s", driver.reconcileCalls, base.runs[id].Stage)
	}
}

type transientNextStepDriver struct {
	*recordingRunner
	calls int
	err   error
}

func (d *transientNextStepDriver) NextBisqStep(context.Context, tradeflow.Order, []db.BisqAction) (*tradeflow.BisqStep, error) {
	d.calls++
	if d.err != nil {
		return nil, d.err
	}
	return nil, nil
}

func TestFundingWaitParksOnceAtBisqDeadline(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	run := store.runs[id]
	now := run.DeadlineAt.Add(-time.Second)
	driver := &transientNextStepDriver{recordingRunner: &recordingRunner{}, err: tradeflow.ErrBisqWaiting}
	alerts := &fakeBisqAnomaly{}
	svc := New(nil, store, nil, driver).WithEnabled(true).WithAnomalyNotifier(alerts).WithNow(func() time.Time { return now })

	svc.Execute(context.Background(), id)
	if run.Stage != db.BisqStageAccepted || alerts.calls != 0 {
		t.Fatal("funding wait was parked before the deadline")
	}
	now = run.DeadlineAt
	svc.Execute(context.Background(), id)
	svc.Execute(context.Background(), id)
	if run.Stage != db.BisqStageReviewRequired || run.ReviewReason == "" || alerts.calls != 1 || alerts.last != run.ReviewReason {
		t.Fatalf("expired wait: stage=%s reason=%q alerts=%+v", run.Stage, run.ReviewReason, alerts)
	}
	if driver.calls != 2 || len(store.actions[id]) != 0 {
		t.Fatalf("parked wait retried or created an intent: calls=%d actions=%v", driver.calls, store.actions[id])
	}
}

func TestPostTakeWaitIgnoresBisqSpendingDeadline(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	store.actions[id] = []db.BisqAction{{Kind: "take", State: "confirmed"}}
	store.runs[id].DeadlineAt = time.Now().Add(-time.Minute)
	driver := &transientNextStepDriver{recordingRunner: &recordingRunner{}, err: tradeflow.ErrBisqWaiting}
	svc := New(nil, store, nil, driver).WithEnabled(true)
	svc.Execute(context.Background(), id)
	driver.err = nil
	svc.Execute(context.Background(), id)
	if store.runs[id].Stage != db.BisqStageTaken {
		t.Fatal("expired spending deadline blocked post-take recovery")
	}
}

func TestExecuteDurableRetriesTransientNextStepErrorWithoutParking(t *testing.T) {
	base := newDurableFake()
	id := seededRun(t, base)
	driver := &transientNextStepDriver{
		recordingRunner: &recordingRunner{},
		err:             errors.New("rpc error: code = ResourceExhausted desc = rate limit exceeded"),
	}
	alerts := &fakeBisqAnomaly{}
	svc := New(nil, base, nil, driver).WithEnabled(true).WithAnomalyNotifier(alerts)

	// Transient rate-limit error during confirmation polling must NOT park the run.
	svc.Execute(context.Background(), id)
	if driver.calls != 1 || base.runs[id].Stage != db.BisqStageAccepted || alerts.calls != 0 {
		t.Fatalf("transient NextBisqStep parked run: calls=%d stage=%s alerts=%d", driver.calls, base.runs[id].Stage, alerts.calls)
	}

	// Next tick succeeds cleanly.
	driver.err = nil
	svc.Execute(context.Background(), id)
	if driver.calls != 2 || base.runs[id].Stage != db.BisqStageTaken {
		t.Fatalf("follow-up tick failed: calls=%d stage=%s", driver.calls, base.runs[id].Stage)
	}
}
func TestAuditDrainBisq(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	driver := &recordingRunner{}
	New(nil, store, nil, driver).WithEnabled(false).WithWorkerEnabled(true).Execute(context.Background(), id)
	if len(driver.orders) > 0 {
		t.Fatalf("new take calls=%d", len(driver.orders))
	}
}

func (f *durableFake) CheckFirstSpend(context.Context, uint, float64) error { return f.firstSpendErr }

func TestFirstSpendPauseDoesNotBlockIntentReconciliation(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	driver := &crashDriver{recordingRunner: &recordingRunner{}}
	svc := New(nil, store, nil, driver).WithEnabled(true)
	store.firstSpendErr = db.ErrNewTradesPaused
	svc.Execute(t.Context(), id)
	if driver.calls != 0 {
		t.Fatal("paused accepted run spent")
	}
	store.firstSpendErr = nil
	svc.Execute(t.Context(), id)
	if driver.calls != 1 {
		t.Fatal("expected one new request")
	}
	store.firstSpendErr = db.ErrNewTradesPaused
	svc.WithEnabled(false).WithWorkerEnabled(true).Execute(t.Context(), id)
	if driver.reconcile != 1 || driver.calls != 1 {
		t.Fatal("lost response was not reconciled exactly once in drain mode")
	}
}

// hedgefullDriver offers buy, hedge and withdrawal in order.
type hedgefullDriver struct {
	*recordingRunner
	performed    []string
	hedgeCtxErr  error
	spotErr      error
	hedgeErr     error
	reconcileErr error
}

func (d *hedgefullDriver) NextBisqStep(_ context.Context, _ tradeflow.Order, actions []db.BisqAction) (*tradeflow.BisqStep, error) {
	receipts := map[string]string{"spot_buy": `{"filled_btc":0.01}`, "open_hedge": `{"hedge":{"btc_notional":0.01}}`, "cex_withdraw": `{}`}
	for i, kind := range []string{"spot_buy", "open_hedge", "cex_withdraw"} {
		if i < len(actions) && actions[i].State == "confirmed" {
			continue
		}
		return &tradeflow.BisqStep{Kind: kind, Request: json.RawMessage(`{}`),
			Perform: func(ctx context.Context, _ string) (json.RawMessage, error) {
				d.performed = append(d.performed, kind)
				if kind == "spot_buy" && d.spotErr != nil {
					return nil, d.spotErr
				}
				if kind == "open_hedge" {
					d.hedgeCtxErr = ctx.Err()
					if d.hedgeErr != nil {
						return nil, d.hedgeErr
					}
				}
				return json.RawMessage(receipts[kind]), nil
			},
			Reconcile: func(context.Context, db.BisqAction) (json.RawMessage, error) {
				if d.reconcileErr != nil {
					return nil, d.reconcileErr
				}
				return json.RawMessage(receipts[kind]), nil
			}}, nil
	}
	return nil, nil
}

// An outage after the buy outlasts the deadline. The late run must confirm the
// buy, open the hedge once and park before the withdrawal.
func TestExpiredRunHedgesBoughtBTCThenParks(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	driver := &hedgefullDriver{recordingRunner: &recordingRunner{}, spotErr: errors.New("reply lost")}
	alerts := &fakeBisqAnomaly{}
	svc := New(nil, store, nil, driver).WithEnabled(true).WithAnomalyNotifier(alerts)
	svc.Execute(t.Context(), id)
	store.runs[id].DeadlineAt = time.Now().Add(-time.Minute)

	// The first query after the outage still fails: keep trying, do not park.
	driver.reconcileErr = context.DeadlineExceeded
	svc.Execute(t.Context(), id)
	if store.runs[id].Stage != db.BisqStageAccepted || alerts.calls != 0 {
		t.Fatalf("parked with an unverified buy: %q", store.runs[id].ReviewReason)
	}
	driver.reconcileErr = nil
	svc.Execute(t.Context(), id)
	svc.Execute(t.Context(), id)
	if got := strings.Join(driver.performed, ","); got != "spot_buy,open_hedge" || driver.hedgeCtxErr != nil {
		t.Fatalf("performed %s, hedge context %v", got, driver.hedgeCtxErr)
	}
	if store.runs[id].Stage != db.BisqStageReviewRequired || alerts.calls != 1 || !strings.Contains(alerts.last, "0.01000000 BTC short is open. Nothing was withdrawn") {
		t.Fatalf("stage=%s alert=%q", store.runs[id].Stage, alerts.last)
	}
}

func TestExpiredRunReportsUnhedgedBTC(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	store.actions[id] = []db.BisqAction{{TransactionID: id, Kind: "spot_buy", State: "confirmed", Receipt: json.RawMessage(`{"filled_btc":0.01}`)}}
	store.runs[id].DeadlineAt = time.Now().Add(-time.Minute)
	driver := &hedgefullDriver{recordingRunner: &recordingRunner{}, hedgeErr: errors.New("margin is insufficient"), reconcileErr: errors.New("order does not exist")}
	alerts := &fakeBisqAnomaly{}
	svc := New(nil, store, nil, driver).WithEnabled(true).WithAnomalyNotifier(alerts)
	svc.Execute(t.Context(), id)
	svc.Execute(t.Context(), id)
	if len(driver.performed) != 1 || !strings.Contains(alerts.last, "UNHEDGED: 0.01000000 BTC") {
		t.Fatalf("performed=%v alert=%q", driver.performed, alerts.last)
	}
}

func TestExpiredRunStopsRetryingAfterGrace(t *testing.T) {
	store := newDurableFake()
	id := seededRun(t, store)
	store.actions[id] = []db.BisqAction{{TransactionID: id, Kind: "spot_buy", State: "intent", Request: json.RawMessage(`{}`)}}
	store.runs[id].DeadlineAt = time.Now().Add(-hedgeRecoveryGrace - time.Second)
	driver := &hedgefullDriver{recordingRunner: &recordingRunner{}, reconcileErr: context.DeadlineExceeded}
	New(nil, store, nil, driver).WithEnabled(true).Execute(t.Context(), id)
	if store.runs[id].Stage != db.BisqStageReviewRequired || len(driver.performed) != 0 {
		t.Fatal("unverified buy retried forever")
	}
}

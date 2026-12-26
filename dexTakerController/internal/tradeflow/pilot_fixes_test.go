package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/pretrade"
)

type previewRejectService struct {
	*fakeService
	previewErr   error
	previewCalls int
}

func (s *previewRejectService) PreviewSpotBuy(_ context.Context, _ float64, _ pretrade.Params) error {
	s.previewCalls++
	return s.previewErr
}

func TestRunBidPreviewsSpotBeforeCreatingTransactionRow(t *testing.T) {
	base := happyFake()
	svc := &previewRejectService{
		fakeService: base,
		previewErr:  errors.New("binance spot live ask exceeds approved price limit"),
	}
	store := newDurableFakeStore()
	tf := New(svc, store)

	order := persistOrder()
	order.IdempotencyKey = "preview-fail-key"
	_, err := tf.Run(context.Background(), order)
	if err == nil {
		t.Fatal("expected spot preview error")
	}
	if svc.previewCalls != 1 {
		t.Fatalf("preview calls = %d, want 1", svc.previewCalls)
	}
	if base.spotCallCount != 0 {
		t.Fatalf("spot buy called %d times after failed preview, want 0", base.spotCallCount)
	}
	if len(store.rows) != 0 {
		t.Fatalf("created %d transaction rows on pre-submission preview failure, want 0", len(store.rows))
	}
}

type bisqHedgeQueryService struct {
	*fakeService
	status *cexaccount.HedgeOrderStatus
}

func (s *bisqHedgeQueryService) QueryHedgeOrder(_ context.Context, _, _, _ string) (*cexaccount.HedgeOrderStatus, error) {
	return s.status, nil
}

func TestBisqOpenHedgeReconcileWaitsWhileWorkingAndParksOnDeadOrder(t *testing.T) {
	base := happyFake()
	svc := &bisqHedgeQueryService{
		fakeService: base,
		status: &cexaccount.HedgeOrderStatus{
			Venue: "binance_futures", Instrument: "BTCUSDT",
			OrderID: "H-1", ClientOrderID: "tf-42-h1",
			Side: "short", Status: "partially_filled", FilledBTC: 0.005,
		},
	}
	tf := New(svc, newFakeStore())
	driver := &ProductionBisqStepDriver{TF: tf}
	order := Order{
		TransactionID:    42,
		HedgeVenue:       "binance_futures",
		HedgeInstrument:  "BTCUSDT",
		HedgeSide:        "short",
		HedgeNotionalBTC: 0.01,
		Leverage:         5,
	}
	step, err := driver.openHedgeStep(order, bisqSpotReceipt{})
	if err != nil {
		t.Fatalf("openHedgeStep: %v", err)
	}
	action := db.BisqAction{Request: json.RawMessage(`{"instrument":"BTCUSDT"}`)}

	// Working order returns ErrBisqWaiting instead of parking immediately.
	if _, err := step.Reconcile(context.Background(), action); !errors.Is(err, ErrBisqWaiting) {
		t.Fatalf("Reconcile(partially_filled) err = %v, want ErrBisqWaiting", err)
	}

	// Terminal dead order returns a real error so bisqexec parks it.
	svc.status.Status = "rejected"
	svc.status.FilledBTC = 0
	if _, err := step.Reconcile(context.Background(), action); err == nil || errors.Is(err, ErrBisqWaiting) {
		t.Fatalf("Reconcile(rejected) err = %v, want non-waiting fatal error", err)
	}
}

func TestSpotRecheckRetiresOnlyProvenNonSubmission(t *testing.T) {
	for _, cause := range []error{cexaccount.ErrSpotNotSubmitted, context.DeadlineExceeded} {
		svc := happyFake()
		svc.spotErr = cause
		store := newDurableFakeStore()
		o := persistOrder()
		o.IdempotencyKey = "recheck"
		if _, err := New(&previewRejectService{fakeService: svc}, store).Run(context.Background(), o); err == nil {
			t.Fatal("expected rejection")
		}
		if tx := store.only(t); tx.TransactionComplete != errors.Is(cause, cexaccount.ErrSpotNotSubmitted) {
			t.Fatalf("cause=%v complete=%t", cause, tx.TransactionComplete)
		}
	}
}

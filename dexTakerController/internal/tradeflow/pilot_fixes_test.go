package tradeflow

import (
	"context"
	"errors"
	"testing"

	"dexTakerController/internal/cexaccount"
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

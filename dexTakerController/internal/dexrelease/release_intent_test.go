package dexrelease

import (
	"context"
	"errors"
	"testing"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
)

type failingReleaseStore struct {
	*fakeStore
	first      bool
	failIntent bool
}

func (s *failingReleaseStore) UpdateTransaction(tx *db.Transaction) error {
	if s.first && (s.failIntent || !tx.DexBtcRelease.IsZero()) {
		s.first = false
		return errors.New("db write failed")
	}
	return s.fakeStore.UpdateTransaction(tx)
}

func TestRestartAfterLostReleaseReceipt(t *testing.T) {
	tx := fiatArrivedTx()
	tx.DexFiatArrival = []byte(`{"source":"operator_manual","operator":"test"}`)
	s := &failingReleaseStore{fakeStore: newFakeStore(tx), first: true}
	r := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "accepted"}}
	w := NewWorker(s, r)
	if err := w.release(context.Background(), 42); err == nil {
		t.Fatal("expected receipt save failure")
	}
	NewWorker(s, r).process(context.Background(), 42)
	if got := s.snapshot(); got.Status != db.StatusTransactionNeedsReview || !got.DexBtcRelease.IsZero() {
		t.Fatalf("unverified release: %+v", got)
	}
	if r.callCount() != 1 {
		t.Fatalf("release requests=%d after first succeeded and save failed", r.callCount())
	}
}

type payoutReader struct{ *fakeReleaser }

func (r payoutReader) ReconcileRelease(_ context.Context, in dexaccount.ReleaseInput) (*dexaccount.ReleaseResult, error) {
	if in.ContractID != "C123" || in.RequestID != 42 {
		return nil, errors.New("incorrect lookup")
	}
	return &dexaccount.ReleaseResult{ReleaseTxID: "confirmed"}, nil
}

func TestReconcileReleaseAfterLostReceipt(t *testing.T) {
	s := &failingReleaseStore{fakeStore: newFakeStore(fiatArrivedTx()), first: true}
	r := payoutReader{&fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "accepted"}}}
	if err := NewWorker(s, r).release(context.Background(), 42); err == nil {
		t.Fatal("receipt save succeeded")
	}
	if err := NewWorker(s, r).release(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	got := s.snapshot()
	meta, err := db.ParseDexOfferCreation(got.DexOfferCreation)
	if err != nil || meta.ReleaseIntent != nil || meta.Execution["release_tx_id"] != "confirmed" || got.Status != db.StatusDexPositionReleased || r.callCount() != 1 {
		t.Fatalf("release outcome: %+v, calls %d", got, r.callCount())
	}
}

func TestTimedOutReleaseAdoptsVerifiedPayoutWithoutResubmission(t *testing.T) {
	store := newFakeStore(fiatArrivedTx())
	venue := payoutReader{&fakeReleaser{err: context.DeadlineExceeded}}
	for range 2 {
		if err := NewWorker(store, venue).release(context.Background(), 42); err != nil {
			t.Fatal(err)
		}
	}
	row := store.snapshot()
	meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
	if err != nil || row.Status != db.StatusDexPositionReleased || meta.Execution["release_tx_id"] != "confirmed" || meta.ReleaseIntent != nil || venue.callCount() != 1 {
		t.Fatalf("release status %s, calls %d, metadata %+v, error %v", row.Status, venue.callCount(), meta, err)
	}
}

type lightningPayoutReader struct{ *fakeReleaser }

func (r lightningPayoutReader) ReconcileRelease(_ context.Context, in dexaccount.ReleaseInput) (*dexaccount.ReleaseResult, error) {
	if in.ContractID != "lake:42" || in.RequestID != 42 {
		return nil, errors.New("incorrect lookup")
	}
	return &dexaccount.ReleaseResult{Verified: true, Raw: map[string]any{"exchange": "robosats", "status": 14}}, nil
}

func TestTimedOutLightningReleaseReconcilesWithVerifiedFlag(t *testing.T) {
	tx := fiatArrivedTx()
	tx.Dex = db.DexRoboSats
	tx.DexOfferCreation = []byte(`{"execution":{"exchange":"robosats","coordinator_id":"lake","position_id":"42"}}`)
	store := newFakeStore(tx)
	venue := lightningPayoutReader{&fakeReleaser{err: context.DeadlineExceeded}}
	for range 2 {
		if err := NewWorker(store, venue).release(context.Background(), 42); err != nil {
			t.Fatalf("lightning release reconcile failed: %v", err)
		}
	}
	row := store.snapshot()
	meta, err := db.ParseDexOfferCreation(row.DexOfferCreation)
	if err != nil || row.Status != db.StatusDexPositionReleased || meta.ReleaseIntent != nil || venue.callCount() != 1 {
		t.Fatalf("status=%s calls=%d meta=%+v err=%v", row.Status, venue.callCount(), meta, err)
	}
}

package dexrelease

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/releaseerr"
)

func outageWorker(store txStore, rel releaser, notifier anomalyNotifier, now *time.Time) *Worker {
	w := NewWorker(store, rel).WithAnomalyNotifier(notifier).WithMaxFailures(2)
	w.maxRetries = 1
	w.now = func() time.Time { return *now }
	return w
}

func releaseIntent(t *testing.T, tx *db.Transaction) *db.VenueIntent {
	t.Helper()
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		t.Fatal(err)
	}
	return meta.ReleaseIntent
}

// A Bisq daemon that is down when the fiat arrives must not park the trade.
func TestUnreachableBisqDaemonKeepsPaidTradeReleasable(t *testing.T) {
	raw, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{Execution: map[string]any{"exchange": "bisq", "trade_id": "B1"}})
	store := newFakeStore(&db.Transaction{ID: 42, Dex: db.DexBisq, Status: db.StatusDexFiatHasArrived, DexOfferCreation: raw, DexFiatArrival: validManualEvidence()})
	down := dexaccount.NewReleaser(nil, bisq.NewClient("127.0.0.1:1", "x"), nil, nil, dexaccount.HodlHodlEscrowConfig{})
	now := time.Now()
	outageWorker(store, down, nil, &now).process(context.Background(), 42)
	row := store.snapshot()
	if row.Status != db.StatusDexFiatHasArrived || releaseIntent(t, row) != nil {
		t.Fatalf("status %s, intent %+v", row.Status, releaseIntent(t, row))
	}

	back := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "payout"}}
	outageWorker(store, back, nil, &now).process(context.Background(), 42)
	if got := store.snapshot().Status; got != db.StatusDexPositionReleased || back.callCount() != 1 {
		t.Fatalf("status %s after the daemon came back, calls %d", got, back.callCount())
	}
}

func TestLongOutageAlertsOnceThenParksWithoutIntent(t *testing.T) {
	store := newFakeStore(fiatArrivedTx())
	rel := &fakeReleaser{err: releaseerr.MarkNotSent(errors.New("connection refused"))}
	notifier := &recordingNotifier{}
	now := time.Now()
	w := outageWorker(store, rel, notifier, &now)
	for range 10 {
		w.process(context.Background(), 42)
		now = now.Add(time.Hour)
	}
	if row := store.snapshot(); row.Status != db.StatusDexFiatHasArrived || notifier.count() != 1 {
		t.Fatalf("after 10h: status %s, alerts %d", row.Status, notifier.count())
	}
	now = now.Add(DefaultOutageMaxAge)
	w.process(context.Background(), 42)
	row := store.snapshot()
	if row.Status != db.StatusTransactionNeedsReview || releaseIntent(t, row) != nil || notifier.count() != 2 ||
		row.StatusReason == nil || !strings.Contains(*row.StatusReason, "no release was sent") {
		t.Fatalf("after the outage limit: %s %v, alerts %d", row.Status, row.StatusReason, notifier.count())
	}
}

func TestOtherFailureDuringOutageStartsItsOwnCount(t *testing.T) {
	w := outageWorker(newFakeStore(fiatArrivedTx()), &fakeReleaser{}, nil, new(time.Time))
	down := releaseerr.MarkNotSent(errors.New("down"))
	for range 5 {
		w.recordFailure(42, down)
	}
	if n, outage := w.recordFailure(42, errors.New("database")); n != 1 || !outage.IsZero() {
		t.Fatalf("failures %d outage %v", n, outage)
	}
}

func TestRefusedReleaseParksAtOnceWithoutIntent(t *testing.T) {
	store := newFakeStore(fiatArrivedTx())
	rel := &fakeReleaser{err: releaseerr.Refusef("trade in dispute")}
	notifier := &recordingNotifier{}
	now := time.Now()
	outageWorker(store, rel, notifier, &now).process(context.Background(), 42)
	if row := store.snapshot(); row.Status != db.StatusTransactionNeedsReview || releaseIntent(t, row) != nil || notifier.count() != 1 {
		t.Fatalf("status %s, intent %+v, alerts %d", row.Status, releaseIntent(t, row), notifier.count())
	}
}

type clearFailsStore struct{ *fakeStore }

func (s clearFailsStore) UpdateTransaction(tx *db.Transaction) error {
	meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if tx.Status == db.StatusDexFiatHasArrived && meta.ReleaseIntent == nil {
		return errors.New("write failed")
	}
	return s.fakeStore.UpdateTransaction(tx)
}

// If the row still holds the intent, a later job must not submit.
func TestUnsentReleaseWithUnclearedIntentIsUncertain(t *testing.T) {
	store := clearFailsStore{newFakeStore(fiatArrivedTx())}
	rel := &fakeReleaser{err: releaseerr.MarkNotSent(errors.New("down"))}
	now := time.Now()
	w := outageWorker(store, rel, nil, &now)
	w.process(context.Background(), 42)
	w.process(context.Background(), 42)
	if row := store.snapshot(); row.Status != db.StatusTransactionNeedsReview || releaseIntent(t, row) == nil || rel.callCount() != 1 {
		t.Fatalf("status %s, calls %d", row.Status, rel.callCount())
	}
}

// Mostro uses the same call to release and to return the bond. Its mark must
// not let a failing bond return be retried as an outage.
func TestDepositReturnFailureIsNotAnOutage(t *testing.T) {
	tx := fiatArrivedTx()
	tx.Status = db.StatusDexPositionReleased
	tx.DexBtcRelease = time.Now()
	tx.TradeMode = "hedgeless_double_collateral"
	tx.BTCRequiredLiquidity, tx.CexBitcoinAmount = 0.02, 0.01
	tx.HubAddress = "bc1qpool"
	store := newFakeStore(tx)
	rel := &fakeReleaser{returnErr: releaseerr.MarkNotSent(fmt.Errorf("relay down"))}
	now := time.Now()
	w := outageWorker(store, rel, nil, &now)
	for range 2 {
		w.process(context.Background(), 42)
	}
	if got := store.snapshot(); got.BTCPoolRefillStatus != "needs_review" {
		t.Fatalf("refill status %q after repeated failures", got.BTCPoolRefillStatus)
	}
}

package dexrelease

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
)

func TestReleaseBlockedAndParkedWithoutValidFiatEvidence(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name     string
		evidence json.RawMessage
	}{
		{name: "missing evidence", evidence: nil},
		{name: "null evidence", evidence: json.RawMessage(`null`)},
		{name: "empty object", evidence: json.RawMessage(`{}`)},
		{name: "unknown source", evidence: json.RawMessage(`{"source":"magic"}`)},
		{name: "manual missing operator", evidence: json.RawMessage(`{"source":"operator_manual","timestamp":"` + now.Format(time.RFC3339) + `"}`)},
		{name: "manual unknown operator", evidence: json.RawMessage(`{"source":"operator_manual","operator":"unknown","timestamp":"` + now.Format(time.RFC3339) + `"}`)},
		{name: "manual missing timestamp", evidence: json.RawMessage(`{"source":"operator_manual","operator":"alice"}`)},
		{name: "push wrong tx id", evidence: json.RawMessage(`{"source":"push","provider":"WISE","source_event_id":"e1","amount_minor":10000,"currency":"EUR","matched_tx":{"id":999,"payment_method":"SEPA"}}`)},
		{name: "push wrong amount", evidence: json.RawMessage(`{"source":"push","provider":"WISE","source_event_id":"e1","amount_minor":9999,"currency":"EUR","matched_tx":{"id":42,"payment_method":"SEPA"}}`)},
		{name: "push wrong currency", evidence: json.RawMessage(`{"source":"push","provider":"WISE","source_event_id":"e1","amount_minor":10000,"currency":"USD","matched_tx":{"id":42,"payment_method":"SEPA"}}`)},
		{name: "push wrong payment method", evidence: json.RawMessage(`{"source":"push","provider":"WISE","source_event_id":"e1","amount_minor":10000,"currency":"EUR","matched_tx":{"id":42,"payment_method":"Revolut"}}`)},
		{name: "push missing required channel", evidence: json.RawMessage(`{"source":"push","provider":"WISE","source_event_id":"e1","amount_minor":10000,"currency":"EUR","required_channels":["email","push"],"confirmed_channels":["push"],"matched_tx":{"id":42,"payment_method":"SEPA"}}`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx := fiatArrivedTx()
			tx.DexFiatArrival = tc.evidence
			store := newFakeStore(tx)
			rel := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "should-never-happen"}}
			notifier := &recordingNotifier{}
			w := NewWorker(store, rel).WithAnomalyNotifier(notifier).WithMaxFailures(5)

			w.process(context.Background(), tx.ID)

			if rel.callCount() != 0 {
				t.Fatalf("releaser called %d times with invalid evidence", rel.callCount())
			}
			got := store.snapshot()
			if got.Status != db.StatusTransactionNeedsReview {
				t.Fatalf("status = %q, want %q", got.Status, db.StatusTransactionNeedsReview)
			}
			if !got.DexBtcRelease.IsZero() {
				t.Fatal("DexBtcRelease should remain zero")
			}
			if notifier.count() != 1 {
				t.Fatalf("expected 1 anomaly alert, got %d", notifier.count())
			}
		})
	}
}

func TestReleaseAcceptsValidNotificationEvidence(t *testing.T) {
	tx := fiatArrivedTx()
	tx.DexFiatArrival = json.RawMessage(`{
		"source":"email",
		"provider":"WISE",
		"source_event_id":"msg-123",
		"amount_minor":10000,
		"currency":"EUR",
		"account_id":5,
		"account_provider":"WISE",
		"required_channels":["email","push"],
		"confirmed_channels":["email","push"],
		"matched_tx":{"id":42,"payment_method":"SEPA"}
	}`)
	store := newFakeStore(tx)
	rel := &fakeReleaser{result: &dexaccount.ReleaseResult{ReleaseTxID: "tx-ok"}}
	w := NewWorker(store, rel)

	if err := w.release(context.Background(), tx.ID); err != nil {
		t.Fatalf("release failed with valid notification evidence: %v", err)
	}
	if rel.callCount() != 1 {
		t.Fatalf("releaser calls = %d, want 1", rel.callCount())
	}
	if got := store.snapshot(); got.Status != db.StatusDexPositionReleased {
		t.Fatalf("status = %q, want %q", got.Status, db.StatusDexPositionReleased)
	}
}

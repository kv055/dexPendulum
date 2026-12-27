package healthcheck

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

type reviewFlagCall struct {
	id       uint
	expected db.TransactionStatus
	reason   string
}

type fakeReviewFlagger struct {
	calls []reviewFlagCall
	err   error
}

func (f *fakeReviewFlagger) FlagTransactionForReview(_ context.Context, id uint, expected db.TransactionStatus, reason string) (bool, error) {
	f.calls = append(f.calls, reviewFlagCall{id: id, expected: expected, reason: reason})
	return f.err == nil, f.err
}

type fakeRoboSatsOrders struct {
	pos   *robosats.Position
	err   error
	calls int
	ref   string
}

func (f *fakeRoboSatsOrders) RoboSatsOrder(_ context.Context, _ uint, ref string) (*robosats.Position, error) {
	f.calls++
	f.ref = ref
	return f.pos, f.err
}

func roboSatsReleasedTransaction(t *testing.T) *db.Transaction {
	t.Helper()
	meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{
		Execution: map[string]any{"exchange": "robosats", "position_id": "4242", "coordinator_id": "satstralia"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &db.Transaction{ID: 7, Dex: db.DexRoboSats, Status: db.StatusDexPositionReleased, DexOfferCreation: meta}
}

func TestBisqDisputeStatesAlertOncePerStateAndFlagRow(t *testing.T) {
	cases := []struct {
		name       string
		trade      bisq.Trade
		wantAlerts int
		wantReason string
	}{
		{name: "no dispute", trade: bisq.Trade{DisputeState: "NO_DISPUTE", TradePeriodState: "FIRST_HALF"}},
		{name: "unpatched daemon", trade: bisq.Trade{TradePeriodState: "SECOND_HALF"}},
		{name: "mediation", trade: bisq.Trade{DisputeState: "MEDIATION_REQUESTED"}, wantAlerts: 1, wantReason: "Bisq dispute: MEDIATION_REQUESTED"},
		{name: "mediation by peer", trade: bisq.Trade{DisputeState: "MEDIATION_STARTED_BY_PEER"}, wantAlerts: 1, wantReason: "Bisq dispute: MEDIATION_STARTED_BY_PEER"},
		{name: "arbitration", trade: bisq.Trade{DisputeState: "DISPUTE_STARTED_BY_PEER"}, wantAlerts: 1, wantReason: "Bisq dispute: DISPUTE_STARTED_BY_PEER"},
		{name: "refund", trade: bisq.Trade{DisputeState: "REFUND_REQUESTED"}, wantAlerts: 1, wantReason: "Bisq dispute: REFUND_REQUESTED"},
		{name: "period over", trade: bisq.Trade{DisputeState: "NO_DISPUTE", TradePeriodState: "TRADE_PERIOD_OVER"}, wantAlerts: 1, wantReason: "Bisq trade period over"},
	}
	for _, tc := range cases {
		for _, status := range []db.TransactionStatus{db.StatusDexPositionTaken, db.StatusDexFiatHasArrived} {
			t.Run(tc.name+"/"+string(status), func(t *testing.T) {
				trade := tc.trade
				source := &fakeBisqPositionSource{trade: &trade}
				notifier := &fakeAnomalyNotifier{enabled: true}
				reviews := &fakeReviewFlagger{}
				h := &HealthChecker{bisq: source, anomaly: notifier, reviews: reviews, repo: &fakeTransactionStore{}}
				tx := bisqTakenTransaction(t)
				tx.ID = 11
				tx.Status = status
				tx.UpdatedAt = time.Now()

				for i := 0; i < 3; i++ {
					if err := h.verify(context.Background(), tx); err != nil {
						t.Fatalf("verify: %v", err)
					}
				}
				if len(notifier.calls) != tc.wantAlerts {
					t.Fatalf("alerts = %d, want %d (%+v)", len(notifier.calls), tc.wantAlerts, notifier.calls)
				}
				if tc.wantReason == "" {
					if len(reviews.calls) != 0 {
						t.Fatalf("unexpected review flag: %+v", reviews.calls)
					}
					return
				}
				// Flag written once; later ticks see the reason already on the row.
				if len(reviews.calls) != 1 || reviews.calls[0].reason != tc.wantReason || reviews.calls[0].expected != status || reviews.calls[0].id != 11 {
					t.Fatalf("review flags = %+v", reviews.calls)
				}
				if tx.Status != status {
					t.Fatalf("status changed to %s", tx.Status)
				}
				if !strings.Contains(notifier.calls[0].detail, "tx=11") {
					t.Fatalf("detail = %q", notifier.calls[0].detail)
				}
			})
		}
	}
}

func TestBisqDisputeAlertsAgainWhenStateChanges(t *testing.T) {
	source := &fakeBisqPositionSource{trade: &bisq.Trade{DisputeState: "MEDIATION_REQUESTED"}}
	notifier := &fakeAnomalyNotifier{enabled: true}
	h := &HealthChecker{bisq: source, anomaly: notifier}
	tx := bisqTakenTransaction(t)

	for _, state := range []string{"MEDIATION_REQUESTED", "MEDIATION_REQUESTED", "REFUND_REQUESTED", "REFUND_REQUESTED"} {
		source.trade.DisputeState = state
		if err := h.verifyBisqPositionTaken(context.Background(), tx); err != nil {
			t.Fatal(err)
		}
	}
	if len(notifier.calls) != 2 {
		t.Fatalf("alerts = %d, want one per state", len(notifier.calls))
	}
}

func TestBisqDisputeAlertRetriesFailedOrDisabledDelivery(t *testing.T) {
	source := &fakeBisqPositionSource{trade: &bisq.Trade{DisputeState: "MEDIATION_REQUESTED"}}
	notifier := &fakeAnomalyNotifier{enabled: false}
	h := &HealthChecker{bisq: source, anomaly: notifier}
	tx := bisqTakenTransaction(t)

	if err := h.verifyBisqPositionTaken(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	notifier.enabled = true
	notifier.err = errors.New("telegram down")
	if err := h.verifyBisqPositionTaken(context.Background(), tx); err == nil {
		t.Fatal("expected delivery error")
	}
	notifier.err = nil
	for i := 0; i < 2; i++ {
		if err := h.verifyBisqPositionTaken(context.Background(), tx); err != nil {
			t.Fatal(err)
		}
	}
	if len(notifier.calls) != 2 {
		t.Fatalf("calls = %d, want failed attempt + one success", len(notifier.calls))
	}
}

func TestBisqFailureTakesPriorityOverDispute(t *testing.T) {
	source := &fakeBisqPositionSource{trade: &bisq.Trade{HasFailed: true, ErrorMessage: "boom", DisputeState: "MEDIATION_REQUESTED"}}
	notifier := &fakeAnomalyNotifier{enabled: true}
	h := &HealthChecker{bisq: source, anomaly: notifier}
	if err := h.verifyBisqPositionTaken(context.Background(), bisqTakenTransaction(t)); err != nil {
		t.Fatal(err)
	}
	if len(notifier.calls) != 1 || notifier.calls[0].reason != "bisq trade failure" {
		t.Fatalf("calls = %+v", notifier.calls)
	}
}

func TestFiatArrivedStaleAlertsOnceAfterDelay(t *testing.T) {
	now := time.Date(2026, time.December, 18, 12, 0, 0, 0, time.UTC)
	notifier := &fakeAnomalyNotifier{enabled: true}
	store := &fakeTransactionStore{}
	h := &HealthChecker{repo: store, anomaly: notifier, fiatArrivedAlertAfter: 30 * time.Minute, now: func() time.Time { return now }}
	tx := roboSatsReleasedTransaction(t)
	tx.Status = db.StatusDexFiatHasArrived
	tx.FiatAmount = 50
	tx.FiatCurrency = "EUR"
	tx.UpdatedAt = now.Add(-10 * time.Minute)
	store.transactions = []db.Transaction{*tx}

	run := func() {
		t.Helper()
		if err := h.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if len(notifier.calls) != 0 {
		t.Fatalf("alerted early: %+v", notifier.calls)
	}
	// A later update to the row must not restart the timer.
	store.transactions[0].UpdatedAt = now.Add(15 * time.Minute)
	now = now.Add(21 * time.Minute)
	run()
	if len(notifier.calls) != 1 {
		t.Fatalf("alerts = %d, want 1", len(notifier.calls))
	}
	if !strings.Contains(notifier.calls[0].detail, "waiting=31m") {
		t.Fatalf("detail = %q", notifier.calls[0].detail)
	}
	now = now.Add(time.Hour)
	run()
	if len(notifier.calls) != 1 {
		t.Fatalf("dedupe failed: %d alerts", len(notifier.calls))
	}

	// Leaving the status forgets the timer; re-entering starts a fresh one.
	store.transactions[0].Status = db.StatusDexPositionReleased
	store.transactions[0].TransactionComplete = true
	run()
	if _, ok := h.fiatArrived[tx.ID]; ok {
		t.Fatal("timer kept after the row left DexFiatHasArrived")
	}
}

func TestFiatArrivedStaleRetriesFailedDeliveryAndCanBeDisabled(t *testing.T) {
	now := time.Date(2026, time.December, 18, 12, 0, 0, 0, time.UTC)
	notifier := &fakeAnomalyNotifier{enabled: true, err: errors.New("telegram down")}
	h := &HealthChecker{anomaly: notifier, fiatArrivedAlertAfter: 30 * time.Minute, now: func() time.Time { return now }}
	tx := &db.Transaction{ID: 3, Dex: db.DexHodlHodl, Status: db.StatusDexFiatHasArrived, UpdatedAt: now.Add(-time.Hour)}

	if err := h.checkFiatArrivedStale(context.Background(), tx); err == nil {
		t.Fatal("expected delivery error")
	}
	notifier.err = nil
	for i := 0; i < 2; i++ {
		if err := h.checkFiatArrivedStale(context.Background(), tx); err != nil {
			t.Fatal(err)
		}
	}
	if len(notifier.calls) != 2 {
		t.Fatalf("calls = %d, want failed attempt + one success", len(notifier.calls))
	}

	disabled := &fakeAnomalyNotifier{enabled: true}
	h = &HealthChecker{anomaly: disabled, now: func() time.Time { return now }}
	if err := h.checkFiatArrivedStale(context.Background(), tx); err != nil || len(disabled.calls) != 0 {
		t.Fatalf("disabled check: err=%v calls=%d", err, len(disabled.calls))
	}
}

func TestRoboSatsReleaseVerification(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		wantComplete bool
		wantAlert    string
		wantReview   bool
	}{
		{name: "successful trade", status: robosats.StatusSuccessfulTrade, wantComplete: true},
		{name: "sending sats", status: robosats.StatusSendingSats},
		{name: "failed buyer invoice", status: robosats.StatusFailedLightning, wantAlert: "robosats buyer lightning payout failed after seller escrow settled"},
		{name: "fiat sent", status: robosats.StatusFiatSent},
		{name: "in dispute", status: robosats.StatusInDispute, wantAlert: "robosats order in dispute after release", wantReview: true},
		{name: "wait dispute resolution", status: robosats.StatusWaitDisputeResolution, wantAlert: "robosats order in dispute after release", wantReview: true},
		{name: "maker lost dispute", status: robosats.StatusMakerLostDispute, wantAlert: "robosats order in dispute after release", wantReview: true},
		{name: "taker lost dispute", status: robosats.StatusTakerLostDispute, wantAlert: "robosats order in dispute after release", wantReview: true},
		{name: "expired", status: robosats.StatusExpired, wantAlert: "robosats order expired or cancelled after release", wantReview: true},
		{name: "cancelled", status: robosats.StatusCancelled, wantAlert: "robosats order expired or cancelled after release", wantReview: true},
		{name: "collaborative cancel", status: robosats.StatusCollaborativeCancel, wantAlert: "robosats order expired or cancelled after release", wantReview: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orders := &fakeRoboSatsOrders{pos: &robosats.Position{ID: "4242", IsSeller: true, IsTaker: true, Status: tc.status, StatusMessage: "msg"}}
			notifier := &fakeAnomalyNotifier{enabled: true}
			store := &fakeTransactionStore{}
			reviews := &fakeReviewFlagger{}
			h := &HealthChecker{repo: store, robosats: orders, anomaly: notifier, reviews: reviews}
			tx := roboSatsReleasedTransaction(t)

			for i := 0; i < 2; i++ {
				if err := h.verify(context.Background(), tx); err != nil {
					t.Fatalf("verify: %v", err)
				}
			}
			if orders.ref != "satstralia:4242" {
				t.Fatalf("order ref = %q", orders.ref)
			}
			if tx.TransactionComplete != tc.wantComplete {
				t.Fatalf("complete = %v, want %v", tx.TransactionComplete, tc.wantComplete)
			}
			if tc.wantComplete {
				if store.updates != 1 || store.updated == nil || !store.updated.TransactionComplete || store.updated.Status != db.StatusDexPositionReleased {
					t.Fatalf("updates=%d updated=%+v", store.updates, store.updated)
				}
				if orders.calls != 1 {
					t.Fatalf("order fetched again after completion: %d", orders.calls)
				}
			} else if store.updates != 0 {
				t.Fatalf("unexpected row update: %+v", store.updated)
			}
			if tc.wantAlert == "" {
				if len(notifier.calls) != 0 || len(reviews.calls) != 0 {
					t.Fatalf("unexpected alert/flag: %+v %+v", notifier.calls, reviews.calls)
				}
				return
			}
			if len(notifier.calls) != 1 || notifier.calls[0].reason != tc.wantAlert {
				t.Fatalf("alerts = %+v, want one %q", notifier.calls, tc.wantAlert)
			}
			if tc.wantReview {
				if len(reviews.calls) != 1 || reviews.calls[0].expected != db.StatusDexPositionReleased {
					t.Fatalf("review flags = %+v", reviews.calls)
				}
			} else if len(reviews.calls) != 0 {
				t.Fatalf("unexpected review flags = %+v", reviews.calls)
			}
		})
	}
}

func TestRoboSatsReleaseVerificationErrors(t *testing.T) {
	tx := roboSatsReleasedTransaction(t)
	h := &HealthChecker{robosats: &fakeRoboSatsOrders{err: errors.New("tor down")}}
	if err := h.verifyDexPositionReleased(context.Background(), tx); err == nil || !strings.Contains(err.Error(), "tor down") {
		t.Fatalf("err = %v", err)
	}

	store := &fakeTransactionStore{updateErr: errors.New("db down")}
	h = &HealthChecker{repo: store, robosats: &fakeRoboSatsOrders{pos: &robosats.Position{ID: "4242", IsSeller: true, IsTaker: true, Status: robosats.StatusSuccessfulTrade}}}
	if err := h.verifyDexPositionReleased(context.Background(), tx); err == nil {
		t.Fatal("expected persist error")
	}
	if tx.TransactionComplete {
		t.Fatal("completion kept in memory after failed persist")
	}
}

func TestFlagForReviewSkipsWhenReasonAlreadySet(t *testing.T) {
	reviews := &fakeReviewFlagger{}
	h := &HealthChecker{reviews: reviews}
	reason := "Bisq dispute: MEDIATION_REQUESTED"
	tx := &db.Transaction{ID: 1, Status: db.StatusDexPositionTaken, StatusReason: &reason}
	if err := h.flagForReview(context.Background(), tx, reason); err != nil {
		t.Fatal(err)
	}
	if len(reviews.calls) != 0 {
		t.Fatalf("calls = %+v", reviews.calls)
	}
	reviews.err = errors.New("db down")
	if err := h.flagForReview(context.Background(), tx, "other"); err == nil {
		t.Fatal("expected flag error")
	}
	if *tx.StatusReason != reason {
		t.Fatalf("reason changed after failed flag: %q", *tx.StatusReason)
	}
}

func durableRoboSatsTakenTransaction(t *testing.T) *db.Transaction {
	t.Helper()
	meta, err := db.MarshalDexOfferCreation(db.DexOfferMeta{
		SelectedOffer: []byte(`{"exchange":"robosats","offer_id":"4242","venue_coordinator_id":"satstralia","quote_id":"q-1"}`),
		Execution:     map[string]any{"exchange": "robosats", "position_id": "4242", "coordinator_id": "satstralia", "robosats_funded": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &db.Transaction{ID: 19, Dex: db.DexRoboSats, Status: db.StatusDexPositionTaken, FiatAmount: 75, FiatCurrency: "EUR", DexOfferCreation: meta}
}

func TestRoboSatsPositionTakenMonitorsDisputesCancelExpiryAndUnexpectedSettlement(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		wantAlert string
	}{
		{name: "sending fiat normal", status: robosats.StatusSendingFiat},
		{name: "in dispute", status: robosats.StatusInDispute, wantAlert: "robosats order in dispute; handle mediation in RoboSats"},
		{name: "wait dispute resolution", status: robosats.StatusWaitDisputeResolution, wantAlert: "robosats order in dispute; handle mediation in RoboSats"},
		{name: "maker lost dispute", status: robosats.StatusMakerLostDispute, wantAlert: "robosats order in dispute; handle mediation in RoboSats"},
		{name: "taker lost dispute", status: robosats.StatusTakerLostDispute, wantAlert: "robosats order in dispute; handle mediation in RoboSats"},
		{name: "cancelled", status: robosats.StatusCancelled, wantAlert: "robosats order cancelled or expired before completion"},
		{name: "expired", status: robosats.StatusExpired, wantAlert: "robosats order cancelled or expired before completion"},
		{name: "collaborative cancel", status: robosats.StatusCollaborativeCancel, wantAlert: "robosats order cancelled or expired before completion"},
		{name: "unexpected settlement", status: robosats.StatusSuccessfulTrade, wantAlert: "robosats order moved to settlement before recorded fiat arrival"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orders := &fakeRoboSatsOrders{pos: &robosats.Position{ID: "4242", Status: tc.status, StatusMessage: "info"}}
			notifier := &fakeAnomalyNotifier{enabled: true}
			reviews := &fakeReviewFlagger{}
			h := &HealthChecker{robosats: orders, anomaly: notifier, reviews: reviews, repo: &fakeTransactionStore{}}
			tx := durableRoboSatsTakenTransaction(t)

			for i := 0; i < 2; i++ {
				if err := h.verify(context.Background(), tx); err != nil {
					t.Fatalf("verify: %v", err)
				}
			}
			if orders.ref != "satstralia:4242" || orders.calls != 2 {
				t.Fatalf("durable RoboSats row not monitored: ref=%q calls=%d", orders.ref, orders.calls)
			}
			if tc.wantAlert == "" {
				if len(notifier.calls) != 0 || len(reviews.calls) != 0 {
					t.Fatalf("unexpected alert/flag: %+v %+v", notifier.calls, reviews.calls)
				}
				return
			}
			if len(notifier.calls) != 1 || notifier.calls[0].reason != tc.wantAlert {
				t.Fatalf("alerts = %+v, want one %q", notifier.calls, tc.wantAlert)
			}
			if len(reviews.calls) != 1 || reviews.calls[0].expected != db.StatusDexPositionTaken {
				t.Fatalf("review flags = %+v", reviews.calls)
			}
		})
	}
}

func TestRoboSatsPositionTakenEscalatesStaleFiatSentOnce(t *testing.T) {
	now := time.Date(2026, time.December, 25, 10, 0, 0, 0, time.UTC)
	orders := &fakeRoboSatsOrders{pos: &robosats.Position{ID: "4242", Status: robosats.StatusFiatSent}}
	notifier := &fakeAnomalyNotifier{enabled: true}
	h := &HealthChecker{
		robosats:                orders,
		anomaly:                 notifier,
		bisqFiatEscalationDelay: 2 * time.Hour,
		now:                     func() time.Time { return now },
	}
	tx := durableRoboSatsTakenTransaction(t)

	if err := h.verify(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if len(notifier.calls) != 0 {
		t.Fatalf("escalated immediately: %+v", notifier.calls)
	}

	now = now.Add(2*time.Hour + time.Minute)
	for i := 0; i < 2; i++ {
		if err := h.verify(context.Background(), tx); err != nil {
			t.Fatal(err)
		}
	}
	if len(notifier.calls) != 1 || !strings.Contains(notifier.calls[0].reason, "buyer marked fiat sent on RoboSats") {
		t.Fatalf("alerts = %+v", notifier.calls)
	}
}

func TestVerifyBisqPositionReleasedBlocksAndAlertsOnDispute(t *testing.T) {
	source := &fakeBisqPositionSource{trade: &bisq.Trade{
		TradeID:           "trade-1",
		DisputeState:      "MEDIATION_REQUESTED",
		TradePeriodState:  "SECOND_HALF",
		IsPayoutPublished: true,
		PayoutTxID:        "payout-tx-should-not-complete",
	}}
	notifier := &fakeAnomalyNotifier{enabled: true}
	reviews := &fakeReviewFlagger{}
	store := &fakeTransactionStore{}
	h := &HealthChecker{bisq: source, anomaly: notifier, reviews: reviews, repo: store}
	tx := bisqTakenTransaction(t)
	tx.ID = 23
	tx.Status = db.StatusDexPositionReleased

	if err := h.verify(context.Background(), tx); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if tx.TransactionComplete || store.updates != 0 {
		t.Fatalf("disputed Bisq release must not complete: complete=%v updates=%d", tx.TransactionComplete, store.updates)
	}
	if len(notifier.calls) != 1 || !strings.Contains(notifier.calls[0].reason, "MEDIATION_REQUESTED") {
		t.Fatalf("alerts = %+v", notifier.calls)
	}
	if len(reviews.calls) != 1 || reviews.calls[0].reason != "Bisq dispute: MEDIATION_REQUESTED" {
		t.Fatalf("review flags = %+v", reviews.calls)
	}
}

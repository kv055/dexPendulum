package tradeflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/cex/binance"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"dexTakerController/internal/pretrade"
)

// scriptedRefill answers refill buys and order lookups from a script. A buy
// without a script fills completely.
type scriptedRefill struct {
	*hedgelessFakeService
	buys    []error // cexaccount.ErrSpotNotFilled stands for an order that closed empty
	ids     []string
	lookup  func(id string) (*cexaccount.SpotOrderResult, error)
	lookups int
}

func (s *scriptedRefill) MarketBuyBTCForRefill(_ context.Context, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	s.ids = append(s.ids, p.SpotClientOrderID)
	s.refillAmounts = append(s.refillAmounts, amount)
	if len(s.buys) > 0 {
		err := s.buys[0]
		s.buys = s.buys[1:]
		if errors.Is(err, cexaccount.ErrSpotNotFilled) {
			return closedEmpty("binance", p.SpotClientOrderID, amount), nil
		}
		return nil, err
	}
	return filledRefill(p.SpotClientOrderID, amount), nil
}

func (s *scriptedRefill) QuerySpotOrder(_ context.Context, _, _, _, id string) (*cexaccount.SpotOrderResult, error) {
	s.lookups++
	return s.lookup(id)
}

func filledRefill(id string, amount float64) *cexaccount.SpotOrderResult {
	return &cexaccount.SpotOrderResult{Provider: "binance", Pair: "BTCEUR", Side: "BUY", RequestedBTC: amount, OrderID: "filled-" + id, ClientOrderID: id,
		Status: "filled", Execution: &cexaccount.ExecutionDetail{FilledBTC: amount, FilledFiat: amount * 50000, OrderStatus: "filled"}}
}

func missingOrder(id string) (*cexaccount.SpotOrderResult, error) {
	return nil, fmt.Errorf("binance: spot order %q: %w", id, binance.ErrSpotOrderNotFound)
}

func notSubmitted(reason string) error {
	return fmt.Errorf("%w: %s", cexaccount.ErrSpotNotSubmitted, reason)
}

type refillAlerts struct{ reasons, details []string }

func (a *refillAlerts) NotifyAnomaly(_ context.Context, _, _, reason, detail string) error {
	a.reasons, a.details = append(a.reasons, reason), append(a.details, detail)
	return nil
}

// fundedRefill runs a HodlHodl trade up to its replacement purchase.
func fundedRefill(t *testing.T, svc *scriptedRefill) (*TradeFlow, *fakeStore, *refillAlerts, uint) {
	t.Helper()
	store, alerts := newFakeStore(), &refillAlerts{}
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{Execution: map[string]any{"contract_id": "c", "exchange": "hodlhodl"}, DepositAddress: "bc1qescrow"}}
	tf := New(svc, store).WithHedgelessExecution(dex, &fakeHedgelessWallet{}).WithAnomalyNotifier(alerts).WithChainConfirmationSource(confirmedChain{})
	order := hedgelessOrder("hodlhodl")
	order.SecurityDepositBTC = 0
	order.RequiredBTCLiquidity = order.BTCAmount
	result, err := tf.Run(t.Context(), order)
	if err != nil {
		t.Fatalf("a refill problem must not fail the live DEX trade: %v", err)
	}
	if row := store.only(t); row.Status != db.StatusDexPositionTaken || result.PoolRefill.Status != row.BTCPoolRefillStatus {
		t.Fatalf("trade %s, refill %s reported as %s", row.Status, row.BTCPoolRefillStatus, result.PoolRefill.Status)
	}
	return tf, store, alerts, result.TransactionID
}

// tickRefill runs the worker once and returns the saved state.
func tickRefill(t *testing.T, tf *TradeFlow, store *fakeStore) (string, refillDetails) {
	t.Helper()
	row, err := store.GetTransaction(store.only(t).ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := tf.advanceRefill(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	row = store.only(t)
	return row.BTCPoolRefillStatus, decodeRefillDetails(row.BTCPoolRefillDetails)
}

func editRefill(t *testing.T, store *fakeStore, edit func(*refillDetails)) {
	t.Helper()
	row := store.only(t)
	details := decodeRefillDetails(row.BTCPoolRefillDetails)
	edit(&details)
	raw, err := json.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	row.BTCPoolRefillDetails = raw
}

func TestRefillRepeatsAPurchaseThatBoughtNothing(t *testing.T) {
	svc := &scriptedRefill{hedgelessFakeService: hedgelessService(), buys: []error{
		notSubmitted("ask above limit"), notSubmitted("ask above limit"), cexaccount.ErrSpotNotFilled, notSubmitted("exchange offline"),
	}}
	tf, store, alerts, _ := fundedRefill(t, svc)
	if got := store.only(t).BTCPoolRefillStatus; got != refillPending {
		t.Fatalf("refill after an unsent order: %s", got)
	}
	for i, want := range []string{refillPending, refillPending, refillPending, refillWithdrawalInitiated} {
		if got, _ := tickRefill(t, tf, store); got != want {
			t.Fatalf("tick %d: %s, want %s", i, got, want)
		}
	}
	// An unsent order keeps its ID. An order the exchange has seen uses it up.
	if want := []string{"rf-1-s1", "rf-1-s1", "rf-1-s1", "rf-1-s2", "rf-1-s2"}; !slices.Equal(svc.ids, want) {
		t.Fatalf("order IDs %v, want %v", svc.ids, want)
	}
	for _, amount := range svc.refillAmounts {
		if amount != svc.refillAmounts[0] {
			t.Fatalf("retry changed the amount: %v", svc.refillAmounts)
		}
	}
	if svc.withdrawCallCount != 1 || len(alerts.reasons) != 1 || !strings.Contains(alerts.details[0], "ask above limit") {
		t.Fatalf("withdrawals=%d alerts=%v", svc.withdrawCallCount, alerts)
	}
	svc.withdrawStatus = &cexaccount.WithdrawalStatus{Provider: "binance", WithdrawalID: "wd-789", CexStatus: "completed", TxHash: "refill-tx"}
	svc.balances = []float64{0.1}
	status, details := tickRefill(t, tf, store)
	if status != refillRestored || len(details.Attempts) != 2 || details.Attempts[0].NothingBought == "" || details.Attempts[1].NothingBought != "" {
		t.Fatalf("pool not restored from the second order: %s %+v", status, details.Attempts)
	}
}

func TestUnclearRefillIsLookedUpAndNeverRepeated(t *testing.T) {
	for name, tc := range map[string]struct {
		lookup func(string) (*cexaccount.SpotOrderResult, error)
		old    bool
		want   string
		buys   int
		sent   int
	}{
		"filled":         {func(id string) (*cexaccount.SpotOrderResult, error) { return filledRefill(id, 0), nil }, false, refillWithdrawalInitiated, 1, 1},
		"closed empty":   {func(id string) (*cexaccount.SpotOrderResult, error) { return closedEmpty("binance", id, 0), nil }, false, refillPending, 1, 0},
		"not found yet":  {missingOrder, false, refillSpotBuyPending, 1, 0},
		"never found":    {missingOrder, true, refillNeedsReview, 1, 0},
		"offline":        {func(string) (*cexaccount.SpotOrderResult, error) { return nil, errors.New("503") }, false, refillSpotBuyPending, 1, 0},
		"offline long":   {func(string) (*cexaccount.SpotOrderResult, error) { return nil, errors.New("503") }, true, refillNeedsReview, 1, 0},
		"someone else's": {func(string) (*cexaccount.SpotOrderResult, error) { return closedEmpty("binance", "rf-2-s1", 0), nil }, true, refillNeedsReview, 1, 0},
		"partial fill": {func(id string) (*cexaccount.SpotOrderResult, error) {
			spot := filledRefill(id, 0.001)
			spot.RequestedBTC, spot.Execution.OrderStatus = 0, "expired"
			return spot, nil
		}, false, refillNeedsReview, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &scriptedRefill{hedgelessFakeService: hedgelessService(), buys: []error{context.DeadlineExceeded}}
			tf, store, alerts, _ := fundedRefill(t, svc)
			if got := store.only(t).BTCPoolRefillStatus; got != refillSpotBuyPending || len(alerts.reasons) != 0 {
				t.Fatalf("after the timeout: %s %v", got, alerts.reasons)
			}
			svc.lookup = func(id string) (*cexaccount.SpotOrderResult, error) {
				spot, err := tc.lookup(id)
				if spot != nil && spot.RequestedBTC == 0 {
					spot.RequestedBTC = svc.refillAmounts[0]
					if spot.Execution.OrderStatus == "filled" {
						spot.Execution.FilledBTC = svc.refillAmounts[0]
					}
				}
				return spot, err
			}
			if tc.old {
				editRefill(t, store, func(d *refillDetails) { d.Attempts[0].CreatedAt = time.Now().Add(-2 * refillRecoveryGrace) })
			}
			got, _ := tickRefill(t, tf, store)
			if got != tc.want || len(svc.ids) != tc.buys || svc.withdrawCallCount != tc.sent || svc.lookups != 1 {
				t.Fatalf("refill=%s buys=%v withdrawals=%d lookups=%d", got, svc.ids, svc.withdrawCallCount, svc.lookups)
			}
			if (got == refillNeedsReview) != (len(alerts.reasons) == 1) && got != refillPending {
				t.Fatalf("alerts=%v for %s", alerts.reasons, got)
			}
			if name != "closed empty" {
				return
			}
			if got, _ := tickRefill(t, tf, store); got != refillWithdrawalInitiated || !slices.Equal(svc.ids, []string{"rf-1-s1", "rf-1-s2"}) {
				t.Fatalf("empty order was not replaced: %s %v", got, svc.ids)
			}
		})
	}
}

func TestUnresolvedAttemptBlocksAnotherPurchase(t *testing.T) {
	svc := &scriptedRefill{hedgelessFakeService: hedgelessService(), buys: []error{context.DeadlineExceeded}}
	tf, store, _, id := fundedRefill(t, svc)
	// A damaged row: waiting for a purchase although one is unresolved.
	store.only(t).BTCPoolRefillStatus = refillPending
	if _, err := beginRefillAttempt(store, id, "bc1qlnd", svc.refillAmounts[0]); err == nil {
		t.Fatal("authorized a second purchase next to an unresolved one")
	}
	if got, details := tickRefill(t, tf, store); got != refillNeedsReview || len(details.Attempts) != 1 || len(svc.ids) != 1 {
		t.Fatalf("refill=%s orders=%v", got, svc.ids)
	}
	editRefill(t, store, func(d *refillDetails) { d.Attempts[0].NothingBought = "expired" })
	store.only(t).BTCPoolRefillStatus = refillPending
	if _, err := beginRefillAttempt(store, id, "bc1qlnd", svc.refillAmounts[0]*2); err == nil {
		t.Fatal("a retry changed the approved amount")
	}
}

func TestRefillRetriesEndWithTheWindow(t *testing.T) {
	svc := &scriptedRefill{hedgelessFakeService: hedgelessService(), buys: []error{notSubmitted("ask above limit")}}
	tf, store, alerts, _ := fundedRefill(t, svc)
	editRefill(t, store, func(d *refillDetails) {
		if left := time.Until(d.RetryUntil); left < 59*time.Minute || left > time.Hour {
			t.Fatalf("retry window %s", left)
		}
		d.RetryUntil = time.Now().Add(-time.Second)
	})
	if got, _ := tickRefill(t, tf, store); got != refillNeedsReview || len(svc.ids) != 1 {
		t.Fatalf("refill=%s buys=%v", got, svc.ids)
	}
	if len(alerts.reasons) != 2 || !strings.Contains(alerts.details[1], "ask above limit") {
		t.Fatalf("alerts=%v", alerts)
	}
	if got, _ := tickRefill(t, tf, store); got != refillNeedsReview || len(svc.ids) != 1 || len(alerts.reasons) != 2 {
		t.Fatal("parked refill moved without an operator")
	}
}

func TestOperatorRetriesParkedRefill(t *testing.T) {
	old := time.Now().Add(-2 * refillRecoveryGrace)
	full := func(id string) (*cexaccount.SpotOrderResult, error) { return filledRefill(id, 0), nil }
	for name, tc := range map[string]struct {
		edit   func(*db.Transaction, *refillDetails)
		lookup func(string) (*cexaccount.SpotOrderResult, error)
		want   string // refill status after the retry, empty when it is refused
		orders []string
	}{
		"proven empty": {func(_ *db.Transaction, d *refillDetails) {
			d.Attempts[0].NothingBought, d.Attempts[0].NotSubmitted = "ask above limit", true
		}, nil, refillPending, []string{"rf-1-s1", "rf-1-s1"}},
		"order missing":     {nil, missingOrder, refillPending, []string{"rf-1-s1", "rf-1-s2"}},
		"order closed":      {nil, func(id string) (*cexaccount.SpotOrderResult, error) { return closedEmpty("binance", id, 0), nil }, refillPending, []string{"rf-1-s1", "rf-1-s2"}},
		"order filled":      {nil, full, refillSpotBuyPending, []string{"rf-1-s1"}},
		"too recent":        {func(_ *db.Transaction, d *refillDetails) { d.Attempts[0].CreatedAt = time.Now() }, missingOrder, "", nil},
		"exchange offline":  {nil, func(string) (*cexaccount.SpotOrderResult, error) { return nil, errors.New("503") }, "", nil},
		"withdrawal begun":  {func(_ *db.Transaction, d *refillDetails) { d.Attempts[0].SpotBoughtAt = old }, full, "", nil},
		"trade parked":      {func(tx *db.Transaction, _ *refillDetails) { tx.Status = db.StatusTransactionNeedsReview }, missingOrder, "", nil},
		"refill running":    {func(tx *db.Transaction, _ *refillDetails) { tx.BTCPoolRefillStatus = refillSpotBuyPending }, missingOrder, "", nil},
		"earlier unsettled": {func(_ *db.Transaction, d *refillDetails) { d.Attempts = append(d.Attempts, d.Attempts[0]) }, missingOrder, "", nil},
		"bisq, no purchase": {func(tx *db.Transaction, d *refillDetails) { tx.Dex, d.Attempts = db.DexBisq, nil }, missingOrder, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &scriptedRefill{hedgelessFakeService: hedgelessService(), buys: []error{context.DeadlineExceeded}}
			tf, store, _, id := fundedRefill(t, svc)
			svc.lookup = func(id string) (*cexaccount.SpotOrderResult, error) {
				spot, err := tc.lookup(id)
				if spot != nil {
					spot.RequestedBTC = svc.refillAmounts[0]
					if spot.Execution.OrderStatus == "filled" {
						spot.Execution.FilledBTC = svc.refillAmounts[0]
					}
				}
				return spot, err
			}
			store.only(t).BTCPoolRefillStatus = refillNeedsReview
			editRefill(t, store, func(d *refillDetails) {
				d.Attempts[0].CreatedAt, d.RetryUntil, d.LastError = old, old, "why it parked"
				if tc.edit != nil {
					tc.edit(store.only(t), d)
				}
			})
			before := *store.only(t)
			got, err := tf.RetryPoolRefill(t.Context(), id, "kili", "order history is empty")
			if len(svc.ids) != 1 || svc.withdrawCallCount != 0 {
				t.Fatal("the operator action moved funds itself")
			}
			if tc.want == "" {
				after := store.only(t)
				if !errors.Is(err, ErrRefillNotRetryable) || after.BTCPoolRefillStatus != before.BTCPoolRefillStatus ||
					string(after.BTCPoolRefillDetails) != string(before.BTCPoolRefillDetails) {
					t.Fatalf("not refused: %v, refill %s", err, after.BTCPoolRefillStatus)
				}
				return
			}
			if err != nil || got.BTCPoolRefillStatus != tc.want {
				t.Fatalf("%v %+v", err, got)
			}
			meta, err := db.ParseDexOfferCreation(got.DexOfferCreation)
			if err != nil || len(meta.ReviewResolutions) != 1 {
				t.Fatalf("decision not recorded: %v", err)
			}
			if r := meta.ReviewResolutions[0]; r.Action != db.ReviewRetryRefill || r.Operator != "kili" || r.Note != "order history is empty" || r.PreviousReason != "why it parked" {
				t.Fatalf("audit record %+v", r)
			}
			if status, _ := tickRefill(t, tf, store); status != refillWithdrawalInitiated || !slices.Equal(svc.ids, tc.orders) || svc.withdrawCallCount != 1 {
				t.Fatalf("worker: %s orders=%v withdrawals=%d", status, svc.ids, svc.withdrawCallCount)
			}
		})
	}
}

func TestBisqRefillRepeatsOnlyARecordedPurchase(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		svc := &scriptedRefill{hedgelessFakeService: hedgelessService()}
		store := &poolReleaseFakeStore{fakeStore: newFakeStore()}
		tf := New(svc, store)
		order := hedgelessOrder("bisq")
		id, err := createHedgelessRow(store, order, .1, "bc1qlnd")
		if err != nil {
			t.Fatal(err)
		}
		order.TransactionID = id
		step, err := (&ProductionBisqStepDriver{TF: tf}).hedgelessRefillStep(order, bisqPreTradeReceipt{LNDWithdrawAddress: "bc1qlnd", PlannedBuyBTC: order.BTCAmount})
		if err != nil {
			t.Fatal(err)
		}
		want := refillNeedsReview
		if recorded {
			svc.buys = []error{cexaccount.ErrSpotNotFilled}
			want = refillWithdrawalInitiated
			// After a crash the executor must hand the attempt over, not park it.
			for _, run := range []func() (json.RawMessage, error){
				func() (json.RawMessage, error) { return step.Perform(t.Context(), "") },
				func() (json.RawMessage, error) { return step.Reconcile(t.Context(), db.BisqAction{}) },
			} {
				raw, err := run()
				var receipt bisqRefillReceipt
				if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt.Status != refillPending {
					t.Fatalf("receipt %s, %v", raw, err)
				}
			}
		}
		store.rows[id].Status = db.StatusDexPositionTaken
		if got, _ := tickRefill(t, tf, store.fakeStore); got != want {
			t.Fatalf("recorded=%t refill=%s buys=%v", recorded, got, svc.ids)
		}
	}
}

func TestRoboSatsRunnerRepeatsAPurchaseThatBoughtNothing(t *testing.T) {
	o := hedgelessOrder("robosats")
	o.QuoteID = "q"
	o.SelectedOffer = []byte(`{"exchange":"robosats","quote_id":"q","venue_coordinator_id":"lake","offer_id":"offer-1"}`)
	store := &roboMemory{fakeStore: newFakeStore(), session: &robosats.Session{Funded: true, Phase: robosats.PhaseChatSent}}
	id, err := createHedgelessRow(store, o, .1, "bc1qtest")
	if err != nil {
		t.Fatal(err)
	}
	store.job = db.RoboSatsJob{TransactionID: id, State: "running", OrderData: []byte(`{"Dex":"robosats","QuoteID":"q"}`)}
	if err := recordHedgelessDEXTaken(store, id, o, &DEXFundingResult{Exchange: "robosats", Method: "lightning", AmountBTC: .018, PaymentHash: "escrow"}, map[string]any{"exchange": "robosats", "robosats_funded": true}); err != nil {
		t.Fatal(err)
	}
	svc := &scriptedRefill{hedgelessFakeService: hedgelessService(), buys: []error{cexaccount.ErrSpotNotFilled}}
	tf := New(svc, store).WithRoboSats(&robosats.Coordinator{Store: store}, true, nil, nil)
	if _, _, err := tf.startRefill(t.Context(), id, o, pretrade.Params{}, "bc1qtest", .018); !errors.Is(err, errRefillPending) {
		t.Fatal(err)
	}
	if err := tf.runRoboSatsJob(t.Context(), store, store.job); err != nil {
		t.Fatal(err)
	}
	if row := store.only(t); row.BTCPoolRefillStatus != refillWithdrawalInitiated || !slices.Equal(svc.ids, []string{"rf-1-s1", "rf-1-s2"}) || store.job.State != "running" {
		t.Fatalf("refill=%s orders=%v job=%s", row.BTCPoolRefillStatus, svc.ids, store.job.State)
	}
}

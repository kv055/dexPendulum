package tradeflow

import (
	"commons/apierror"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/cex"
)

// durableFakeStore extends fakeStore with the idempotency + quote-binding
// surface of the production repository.
type durableFakeStore struct {
	*fakeStore
	keys   map[string]uint
	quotes map[string]uint
}

func newDurableFakeStore() *durableFakeStore {
	return &durableFakeStore{fakeStore: newFakeStore(), keys: map[string]uint{}, quotes: map[string]uint{}}
}

func (s *durableFakeStore) ClaimTradeflowIdempotencyKey(_ context.Context, key string) (uint, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return 0, false, errors.New("tradeflow idempotency key is required")
	}
	if tx, ok := s.keys[key]; ok {
		return tx, false, nil
	}
	s.keys[key] = 0
	return 0, true, nil
}

func (s *durableFakeStore) BindTradeflowIdempotencyKey(_ context.Context, key string, txID uint, _ string) error {
	if cur, ok := s.keys[key]; !ok || (cur != 0 && cur != txID) {
		return errors.New("tradeflow idempotency key is already bound to another trade")
	}
	s.keys[key] = txID
	return nil
}

func (s *durableFakeStore) ReleaseTradeflowIdempotencyKey(_ context.Context, key string) error {
	if tx, ok := s.keys[key]; ok && tx == 0 {
		delete(s.keys, key)
	}
	return nil
}

func (s *durableFakeStore) BindExecutionQuote(_ context.Context, quoteID string, txID uint) error {
	if cur, ok := s.quotes[quoteID]; ok && cur != txID {
		return errors.New("execution quote is already bound to another trade")
	}
	s.quotes[quoteID] = txID
	return nil
}

func TestRun_DuplicateIdempotencyKeyReplaysWithoutRetrading(t *testing.T) {
	svc := happyFake()
	store := newDurableFakeStore()
	tf := New(svc, store)

	order := persistOrder()
	order.IdempotencyKey = "key-1"
	first, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if first.TransactionID == 0 {
		t.Fatal("first Run recorded no transaction")
	}

	second, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("replayed Run: %v", err)
	}
	if second.TransactionID != first.TransactionID {
		t.Fatalf("replay transaction = %d, want %d", second.TransactionID, first.TransactionID)
	}
	if second.SpotBuy == nil || second.SpotBuy.OrderID != "spot-123" ||
		second.Hedge == nil || second.Hedge.OrderID != "hedge-456" ||
		second.Withdrawal == nil || second.Withdrawal.WithdrawalID != "wd-789" {
		t.Fatalf("replay legs do not match the recorded trade: %+v", second)
	}
	if svc.spotCallCount != 1 || svc.hedgeCallCount != 1 || svc.withdrawCallCount != 1 {
		t.Fatalf("financial calls: spot=%d hedge=%d withdraw=%d, want 1 each",
			svc.spotCallCount, svc.hedgeCallCount, svc.withdrawCallCount)
	}
	if len(store.rows) != 1 {
		t.Fatalf("stored rows = %d, want 1", len(store.rows))
	}
}

func TestRun_MissingIdempotencyKeyRejectedOnDurableStore(t *testing.T) {
	svc := happyFake()
	store := newDurableFakeStore()

	_, err := New(svc, store).Run(context.Background(), persistOrder())
	if err == nil || apierror.CodeOf(err) != CodeIdempotencyRequired {
		t.Fatalf("error = %v, want code %s", err, CodeIdempotencyRequired)
	}
	if svc.spotCallCount != 0 || svc.hedgeCallCount != 0 || svc.withdrawCallCount != 0 {
		t.Fatal("no financial step may run without an idempotency key")
	}
	if len(store.rows) != 0 {
		t.Fatalf("stored rows = %d, want 0", len(store.rows))
	}
}

func TestRun_InFlightKeyIsConflictWithoutTrading(t *testing.T) {
	svc := happyFake()
	store := newDurableFakeStore()
	if _, claimed, err := store.ClaimTradeflowIdempotencyKey(context.Background(), "in-flight"); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}

	order := persistOrder()
	order.IdempotencyKey = "in-flight"
	_, err := New(svc, store).Run(context.Background(), order)
	var conflict *IdempotencyConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("error = %v, want IdempotencyConflict", err)
	}
	if svc.spotCallCount != 0 || svc.hedgeCallCount != 0 || svc.withdrawCallCount != 0 {
		t.Fatal("a conflicting retry must not trade")
	}
}

func TestRun_ReplayedTransactionIDReplaysResult(t *testing.T) {
	svc := happyFake()
	store := newDurableFakeStore()
	tf := New(svc, store)

	order := persistOrder()
	order.IdempotencyKey = "key-tx"
	first, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	resume := persistOrder()
	resume.TransactionID = first.TransactionID
	replay, err := tf.Run(context.Background(), resume)
	if err != nil {
		t.Fatalf("resumed Run: %v", err)
	}
	if replay.TransactionID != first.TransactionID || replay.Withdrawal == nil {
		t.Fatalf("replay = %+v, want recorded trade %d", replay, first.TransactionID)
	}
	if svc.spotCallCount != 1 || svc.hedgeCallCount != 1 || svc.withdrawCallCount != 1 {
		t.Fatal("resuming a finished transaction must not trade again")
	}
}

func TestRun_UnfinishedTransactionIDIsConflict(t *testing.T) {
	for want, hedgeErr := range map[db.TransactionStatus]error{
		db.StatusHedgeFailedNeedsReview: fmt.Errorf("%w: margin", cex.ErrRefused),
		db.StatusCexTradeflowStarted:    errors.New("reply lost"),
	} {
		svc := happyFake()
		svc.hedgeErr = hedgeErr
		svc.livePositions = nil
		store := newDurableFakeStore()
		tf := New(svc, store)

		order := persistOrder()
		order.IdempotencyKey = "key-parked"
		if _, err := tf.Run(context.Background(), order); err == nil {
			t.Fatal("expected hedge failure")
		}
		row := store.only(t)
		if row.Status != want {
			t.Fatalf("status = %s, want %s", row.Status, want)
		}
		spotCalls, hedgeCalls, withdrawCalls := svc.spotCallCount, svc.hedgeCallCount, svc.withdrawCallCount

		resume := persistOrder()
		resume.TransactionID = row.ID
		_, err := tf.Run(context.Background(), resume)
		var conflict *IdempotencyConflict
		if !errors.As(err, &conflict) || conflict.TransactionID != row.ID {
			t.Fatalf("%s: error = %v, want IdempotencyConflict for transaction %d", want, err, row.ID)
		}
		if svc.spotCallCount != spotCalls || svc.hedgeCallCount != hedgeCalls || svc.withdrawCallCount != withdrawCalls {
			t.Fatalf("%s: starting the same transaction again must not trade", want)
		}
	}
}

func TestRun_QuoteBoundElsewhereIsConflictBeforeFundsMove(t *testing.T) {
	svc := happyFake()
	store := newDurableFakeStore()
	store.quotes["q-1"] = 999

	order := persistOrder()
	order.IdempotencyKey = "key-quote"
	order.QuoteID = "q-1"
	_, err := New(svc, store).Run(context.Background(), order)
	var conflict *IdempotencyConflict
	if !errors.As(err, &conflict) || conflict.TransactionID == 0 {
		t.Fatalf("error = %v, want IdempotencyConflict with transaction", err)
	}
	if svc.spotCallCount != 0 || svc.hedgeCallCount != 0 || svc.withdrawCallCount != 0 {
		t.Fatal("a quote conflict must park before any financial step")
	}
	row, rerr := store.GetTransaction(conflict.TransactionID)
	if rerr != nil || row.Status != db.StatusCexTradeflowNeedsReview {
		t.Fatalf("parked row = %+v, %v", row, rerr)
	}
}

func TestRunHedgeless_DuplicateIdempotencyKeyFundsOnce(t *testing.T) {
	svc := hedgelessService()
	store := newDurableFakeStore()
	dex := &fakeHedgelessDEX{result: &dexaccount.TakeResult{
		Execution:      map[string]any{"contract_id": "contract-1", "exchange": "hodlhodl"},
		DepositAddress: "bc1qescrow",
	}}
	wallet := &fakeHedgelessWallet{}
	tf := New(svc, store).WithHedgelessExecution(dex, wallet)

	order := hedgelessOrder("hodlhodl")
	order.SecurityDepositBTC = 0
	order.RequiredBTCLiquidity = order.BTCAmount
	order.IdempotencyKey = "hedge-key-1"
	first, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}

	second, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("replayed Run: %v", err)
	}
	if second.TransactionID != first.TransactionID {
		t.Fatalf("replay transaction = %d, want %d", second.TransactionID, first.TransactionID)
	}
	if dex.takeCalls != 1 || wallet.sendCalls != 1 {
		t.Fatalf("DEX take=%d wallet sends=%d, want 1 each", dex.takeCalls, wallet.sendCalls)
	}
	if svc.refillCalls != 1 {
		t.Fatalf("refill buys = %d, want 1", svc.refillCalls)
	}
}

func TestRunRejectsMissingOfferLinkageAndStartedRow(t *testing.T) {
	for _, field := range []string{"offer", "dex", "started"} {
		t.Run(field, func(t *testing.T) {
			svc, store, order := happyFake(), newDurableFakeStore(), persistOrder()
			order.IdempotencyKey = "same"
			switch field {
			case "offer":
				order.OfferID = " "
			case "dex":
				order.Dex = ""
			case "started":
				id, err := createTradeflowRow(store, order, "bc1qtest", "onchain_hub")
				if err != nil {
					t.Fatal(err)
				}
				order.TransactionID = id
			}
			tf := New(svc, store)
			for i := 0; i < 2; i++ {
				if _, err := tf.Run(context.Background(), order); err == nil {
					t.Fatal("unsafe request accepted")
				}
			}
			if svc.spotCallCount+svc.hedgeCallCount+svc.withdrawCallCount != 0 || len(store.keys) != 0 {
				t.Fatal("invalid request admitted or money moved")
			}
		})
	}
}

package db

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"dexTakerController/internal/testdb"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// This suite uses the real migrations and PostgreSQL locks/constraints. The
// supplied database is never truncated: all test objects live in a fresh schema.
func bisqPostgres(t *testing.T) (*TransactionRepository, *gorm.DB) {
	t.Helper()
	database := testdb.Open(t)
	if err := database.AutoMigrate(&Transaction{}); err != nil {
		t.Fatal(err)
	}
	// Mirror production enum and check constraints so empty strings never slip past tests.
	for _, sql := range []string{
		`CREATE TYPE cex_provider AS ENUM ('binance','kraken','coinbase')`,
		`ALTER TABLE transactions ALTER COLUMN cex_hedging_position TYPE cex_provider USING NULLIF(cex_hedging_position, '')::cex_provider`,
		`ALTER TABLE transactions ADD CONSTRAINT bisq_pool_status CHECK(btc_pool_refill_status IS NULL OR btc_pool_refill_status IN ('pending','spot_buy_pending','spot_bought','withdrawal_initiated','awaiting_security_deposit','restored','needs_review'))`,
	} {
		if err := database.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := database.Exec(`CREATE TABLE accounts(id BIGSERIAL PRIMARY KEY);
CREATE TABLE payment_methods(name TEXT, account_id BIGINT, is_active BOOLEAN)`).Error; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"20260916190000_bisq_execution_safety.sql", "20260917090000_bisq_durable_actions.sql", "20260925120000_app_settings.sql"} {
		raw, err := os.ReadFile("../../../dexUnifiedApi/db/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.Exec(string(raw)).Error; err != nil {
			t.Fatal(err)
		}
	}
	return NewTransactionRepository(database), database
}

func insertBisqQuote(t *testing.T, repo *TransactionRepository) *BisqExecutionQuote {
	t.Helper()
	quote := &BisqExecutionQuote{ID: uuid.NewString(), OfferID: "offer-1", TradeMode: "hedgefull_single_collateral", PaymentAccountID: "account-1", FundingAddress: "test-address", Quote: json.RawMessage(`{}`), Limits: json.RawMessage(`{}`), ResolvedRoute: json.RawMessage(`{}`), ExpiresAt: time.Now().Add(time.Minute)}
	if err := repo.CreateBisqExecutionQuote(context.Background(), quote); err != nil {
		t.Fatal(err)
	}
	return quote
}

func buildBisqTestRow(q *BisqExecutionQuote, now time.Time) (*Transaction, error) {
	raw, err := MarshalDexOfferCreation(DexOfferMeta{BisqExecution: &BisqExecutionPlan{Version: 2, QuoteID: q.ID, Stage: BisqStageAccepted, DeadlineAt: now.Add(30 * time.Minute)}})
	return &Transaction{Dex: DexBisq, TradeMode: q.TradeMode, Status: StatusCexTradeflowStarted, DexOfferCreation: raw}, err
}

func TestBisqPostgresAtomicAcceptance(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()
	quote := insertBisqQuote(t, repo)
	// Fail AFTER inserting the transaction, proving the entire acceptance rolls back.
	if err := database.Exec(`CREATE FUNCTION reject_bisq_run() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected failure'; END $$;
CREATE TRIGGER reject_bisq_run BEFORE INSERT ON bisq_execution_runs FOR EACH ROW EXECUTE FUNCTION reject_bisq_run()`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AcceptBisqQuote(ctx, quote.ID, "key-1", buildBisqTestRow); err == nil {
		t.Fatal("injected failure was not returned")
	}
	var count int64
	database.Model(&Transaction{}).Count(&count)
	if count != 0 {
		t.Fatal("failed acceptance left an executable transaction")
	}
	if err := database.Exec("DROP TRIGGER reject_bisq_run ON bisq_execution_runs").Error; err != nil {
		t.Fatal(err)
	}
	const workers = 10
	ids := make(chan uint, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			row, err := repo.AcceptBisqQuote(ctx, quote.ID, "key-1", buildBisqTestRow)
			if err != nil {
				errs <- err
				return
			}
			ids <- row.ID
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var id uint
	for got := range ids {
		if id != 0 && id != got {
			t.Fatal("concurrent retries created distinct executions")
		}
		id = got
	}
	database.Model(&Transaction{}).Count(&count)
	if count != 1 {
		t.Fatalf("transactions=%d", count)
	}
	stored, err := repo.GetBisqExecutionQuote(ctx, quote.ID)
	if err != nil || stored.TransactionID == nil || *stored.TransactionID != id || stored.AcceptedAt == nil {
		t.Fatalf("quote binding not atomic: %+v %v", stored, err)
	}
	if _, err := repo.AcceptBisqQuote(ctx, quote.ID, "different-key", buildBisqTestRow); !errors.Is(err, ErrBisqConflict) {
		t.Fatalf("quote accepted twice with different keys: %v", err)
	}
	other := insertBisqQuote(t, repo)
	if _, err := repo.AcceptBisqQuote(ctx, other.ID, "key-1", buildBisqTestRow); !errors.Is(err, ErrBisqConflict) {
		t.Fatalf("idempotency key reused across quotes: %v", err)
	}
	if _, err := repo.AcceptBisqQuote(ctx, other.ID, "key-2", buildBisqTestRow); !errors.Is(err, ErrBisqConflict) {
		t.Fatalf("second trade stole durable reservation: %v", err)
	}
}

func TestBisqPostgresFencingAndReceiptPreservation(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()
	quote := insertBisqQuote(t, repo)
	row, err := repo.AcceptBisqQuote(ctx, quote.ID, "key", buildBisqTestRow)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := repo.ClaimBisqRun(ctx, row.ID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{lease.Owner, uuid.NewString()} {
		if _, err := repo.ClaimBisqRun(ctx, row.ID, owner); !errors.Is(err, ErrBisqLeaseLost) {
			t.Fatalf("active lease reacquired: %v", err)
		}
	}
	action := BisqAction{Kind: "buy", ExternalKey: "buy-key", Request: json.RawMessage(`{"max_fiat":"100.00"}`)}
	created, err := repo.BeginBisqAction(ctx, *lease, action)
	if err != nil || !created {
		t.Fatalf("intent: %v %v", created, err)
	}
	if created, err := repo.BeginBisqAction(ctx, *lease, action); err != nil || created {
		t.Fatalf("intent duplicated: %v %v", created, err)
	}
	if err := database.Exec("UPDATE bisq_execution_leases SET lease_until=clock_timestamp()-interval '1 second' WHERE transaction_id=?", row.ID).Error; err != nil {
		t.Fatal(err)
	}
	next, err := repo.ClaimBisqRun(ctx, row.ID, uuid.NewString())
	if err != nil || next.Fence <= lease.Fence {
		t.Fatalf("fence did not increase: %+v %v", next, err)
	}
	receipt := json.RawMessage(`{"order_id":"bought-once","btc":"0.01"}`)
	if err := repo.CompleteBisqAction(ctx, *lease, "buy", receipt); !errors.Is(err, ErrBisqLeaseLost) {
		t.Fatalf("stale receipt writer was not fenced: %v", err)
	}
	if err := repo.ParkBisqRun(ctx, *lease, "stale worker"); !errors.Is(err, ErrBisqLeaseLost) {
		t.Fatalf("stale review writer was not fenced: %v", err)
	}
	_ = repo.ReleaseBisqLease(ctx, *lease)
	if err := repo.RenewBisqLease(ctx, *next); err != nil {
		t.Fatalf("stale release stole current lease: %v", err)
	}
	if err := repo.CompleteBisqAction(ctx, *next, "buy", receipt); err != nil {
		t.Fatal(err)
	}
	// A separate receipt/display writer completes after the worker read its row.
	if err := database.Model(row).Updates(map[string]any{"cex_bitcoin_amount": 0.01, "cex_transaction_details": receipt}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`UPDATE transactions SET dex_offer_creation = dex_offer_creation || '{"newer_adapter_receipt":{"order":"bought-once"}}'::jsonb WHERE id=?`, row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.ParkBisqRun(ctx, *next, "operator review"); err != nil {
		t.Fatal(err)
	}
	if err := database.First(row, row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.CexBitcoinAmount != 0.01 || !strings.Contains(string(row.CexTransactionDetails), "bought-once") || row.Status != StatusTransactionNeedsReview {
		t.Fatalf("parking overwrote financial evidence: %+v", row)
	}
	if !strings.Contains(string(row.DexOfferCreation), "newer_adapter_receipt") {
		t.Fatal("parking discarded metadata unknown to the current model")
	}
	_, actions, err := repo.GetBisqRun(ctx, row.ID)
	if err != nil || len(actions) != 1 || actions[0].State != "confirmed" {
		t.Fatalf("ledger lost receipt: %+v %v", actions, err)
	}
	var reserved int64
	database.Table("bisq_execution_reservations").Where("transaction_id=?", row.ID).Count(&reserved)
	if reserved != 1 {
		t.Fatal("review released financially active reservation")
	}
}

func TestBisqPostgresDeadlineAndLinkedAccount(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()
	quote := insertBisqQuote(t, repo)
	row, err := repo.AcceptBisqQuote(ctx, quote.ID, "key", buildBisqTestRow)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := repo.ClaimBisqRun(ctx, row.ID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Exec("UPDATE bisq_execution_runs SET deadline_at=clock_timestamp()-interval '1 second' WHERE transaction_id=?", row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := repo.BeginBisqAction(ctx, *lease, BisqAction{Kind: "take", ExternalKey: "take-key", Request: json.RawMessage(`{}`)}); !errors.Is(err, ErrBisqExpired) {
		t.Fatalf("expired execution started an action: %v", err)
	}
	// A late hedge is allowed only for BTC that was already bought.
	hedge := BisqAction{Kind: "open_hedge", ExternalKey: "hedge-key", Request: json.RawMessage(`{}`)}
	if _, err := repo.BeginBisqAction(ctx, *lease, hedge); !errors.Is(err, ErrBisqExpired) {
		t.Fatalf("late hedge without a purchase: %v", err)
	}
	if err := repo.ParkBisqRun(ctx, *lease, "expired before spending"); err != nil {
		t.Fatal(err)
	}
	var reserved int64
	database.Table("bisq_execution_reservations").Count(&reserved)
	if reserved != 0 {
		t.Fatal("unspent expiry leaked reservation")
	}
	if err := database.Exec(`INSERT INTO accounts(id) VALUES(1),(2);
INSERT INTO payment_methods VALUES('SEPA',2,true);
INSERT INTO bisq_payment_account_mappings(local_account_id,payment_method_name,currency,bisq_payment_account_id)
VALUES(1,'SEPA','EUR','stale-account'),(2,'SEPA','EUR','current-account')`).Error; err != nil {
		t.Fatal(err)
	}
	mapping, err := repo.GetBisqPaymentAccountMapping(ctx, "SEPA", "EUR")
	if err != nil || mapping == nil || mapping.BisqPaymentAccountID != "current-account" {
		t.Fatalf("selected stale mapping: %+v %v", mapping, err)
	}
}

func TestBisqPostgresLegacyRunBlocksNewFunding(t *testing.T) {
	repo, _ := bisqPostgres(t)
	quote := insertBisqQuote(t, repo)
	raw, err := MarshalDexOfferCreation(DexOfferMeta{BisqExecution: &BisqExecutionPlan{Version: 1, Stage: BisqStageAccepted}})
	if err != nil {
		t.Fatal(err)
	}
	legacy := &Transaction{Dex: DexBisq, Status: StatusCexTradeflowStarted, DexOfferCreation: raw}
	if err := repo.CreateTransaction(legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AcceptBisqQuote(context.Background(), quote.ID, "key", buildBisqTestRow); !errors.Is(err, ErrBisqConflict) {
		t.Fatalf("new funding overlapped an unreconciled legacy execution: %v", err)
	}
}

func TestBisqPoolReservationReleaseAndDepositReturnSweepPostgres(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()

	// 1. Accept hedgeless Bisq quote, finish run, then release lnd-pool reservation.
	quote := &BisqExecutionQuote{
		ID: uuid.NewString(), OfferID: "offer-hl-1", TradeMode: "hedgeless_double_collateral",
		PaymentAccountID: "acct-1", FundingAddress: "bc1qdest",
		Quote: json.RawMessage(`{}`), Limits: json.RawMessage(`{}`), ResolvedRoute: json.RawMessage(`{}`),
		ExpiresAt: time.Now().Add(time.Minute),
	}
	if err := repo.CreateBisqExecutionQuote(ctx, quote); err != nil {
		t.Fatal(err)
	}
	row, err := repo.AcceptBisqQuote(ctx, quote.ID, "hl-key-1", func(q *BisqExecutionQuote, now time.Time) (*Transaction, error) {
		raw, err := MarshalDexOfferCreation(DexOfferMeta{BisqExecution: &BisqExecutionPlan{Version: 2, QuoteID: q.ID, Stage: BisqStageAccepted, DeadlineAt: now.Add(30 * time.Minute)}})
		return &Transaction{
			Dex: DexBisq, TradeMode: q.TradeMode, Status: StatusHedgelessTradeStarted,
			BTCRequiredLiquidity: 0.0116, CexBitcoinAmount: 0.01, BTCPoolRefillStatus: "pending", DexOfferCreation: raw,
		}, err
	})
	if err != nil {
		t.Fatalf("AcceptBisqQuote hedgeless with production enum/check constraints: %v", err)
	}
	lease, err := repo.ClaimBisqRun(ctx, row.ID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.BeginBisqAction(ctx, *lease, BisqAction{Kind: "take", ExternalKey: "take-1", Request: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CompleteBisqAction(ctx, *lease, "take", json.RawMessage(`{"trade_id":"t-hl","fiat_amount":550}`)); err != nil {
		t.Fatal(err)
	}
	// Post-take refill_pool must still be allowed after DeadlineAt expires.
	if err := database.Exec("UPDATE bisq_execution_runs SET deadline_at=clock_timestamp()-interval '1 minute' WHERE transaction_id=?", row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if created, err := repo.BeginBisqAction(ctx, *lease, BisqAction{Kind: "refill_pool", ExternalKey: "refill-1", Request: json.RawMessage(`{}`)}); err != nil || !created {
		t.Fatalf("post-take refill_pool blocked after deadline: created=%v err=%v", created, err)
	}
	if err := repo.CompleteBisqAction(ctx, *lease, "refill_pool", json.RawMessage(`{"status":"withdrawal_initiated"}`)); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishBisqRun(ctx, *lease); err != nil {
		t.Fatal(err)
	}
	// A stale snapshot cannot release a newer reservation.
	fresh, err := repo.GetTransaction(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	fresh.BTCPoolRefillStatus = "restored"
	stale := *fresh
	stale.UpdatedAt = fresh.UpdatedAt.Add(-time.Second)
	if err := repo.RestoreBisqPool(ctx, &stale); !errors.Is(err, ErrStaleTransaction) {
		t.Fatalf("expected stale pool update rejection, got %v", err)
	}
	var held int64
	if err := database.Table("bisq_execution_reservations").Where("transaction_id=? AND resource='lnd-pool'", row.ID).Count(&held).Error; err != nil || held != 1 {
		t.Fatalf("stale update lost reservation: count=%d err=%v", held, err)
	}
	if err := repo.RestoreBisqPool(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	var reserved int64
	database.Table("bisq_execution_reservations").Where("transaction_id=?", row.ID).Count(&reserved)
	if reserved != 0 {
		t.Fatalf("reservations remaining after pool release = %d, want 0", reserved)
	}

	// 2. ListReleasePendingTransactionIDs sweeps DexFiatHasArrived AND released hedgeless rows with pending deposit return.
	mustCreate := func(tx *Transaction) uint {
		t.Helper()
		if err := repo.CreateTransaction(tx); err != nil {
			t.Fatal(err)
		}
		return tx.ID
	}
	idFiatArrived := mustCreate(&Transaction{Dex: DexBisq, Status: StatusDexFiatHasArrived})
	idDepositPending := mustCreate(&Transaction{
		Dex: DexBisq, Status: StatusDexPositionReleased, TradeMode: "hedgeless_double_collateral",
		BTCRequiredLiquidity: 0.0116, CexBitcoinAmount: 0.01, BTCPoolRefillStatus: "needs_review",
		BTCPoolRefillDetails: json.RawMessage(`{"security_deposit_return":{"status":"pending"}}`),
	})
	_ = mustCreate(&Transaction{
		Dex: DexBisq, Status: StatusDexPositionReleased, TradeMode: "hedgeless_double_collateral",
		BTCRequiredLiquidity: 0.0116, CexBitcoinAmount: 0.01, BTCPoolRefillStatus: "awaiting_security_deposit",
		BTCPoolRefillDetails: json.RawMessage(`{"security_deposit_return":{"status":"initiated","txid":"tx-1"}}`),
	})
	_ = mustCreate(&Transaction{
		Dex: DexBisq, Status: StatusDexPositionReleased, TradeMode: "hedgeless_double_collateral",
		BTCRequiredLiquidity: 0.0116, CexBitcoinAmount: 0.01, BTCPoolRefillStatus: "restored",
	})
	ids, err := repo.ListReleasePendingTransactionIDs(ctx)
	if err != nil {
		t.Fatalf("ListReleasePendingTransactionIDs: %v", err)
	}
	if len(ids) != 2 || ids[0] != idFiatArrived || ids[1] != idDepositPending {
		t.Fatalf("ListReleasePendingTransactionIDs = %v, want [%d %d]", ids, idFiatArrived, idDepositPending)
	}
}

func TestBisqUnsubmittedSpotReleasesAdmissionPostgres(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()
	q := insertBisqQuote(t, repo)
	row, err := repo.AcceptBisqQuote(ctx, q.ID, "unsubmitted", buildBisqTestRow)
	if err != nil {
		t.Fatal(err)
	}
	l, err := repo.ClaimBisqRun(ctx, row.ID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"pretrade_check", "spot_buy"} {
		if ok, err := repo.BeginBisqAction(ctx, *l, BisqAction{Kind: kind, ExternalKey: kind, Request: json.RawMessage(`{}`)}); err != nil || !ok {
			t.Fatalf("%s: %v", kind, err)
		}
		if kind == "pretrade_check" {
			if err := repo.CompleteBisqAction(ctx, *l, kind, json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := repo.AbortUnsubmittedBisqSpot(ctx, *l, "ask above limit"); err != nil {
		t.Fatal(err)
	}
	var reserved int64
	if err := database.Table("bisq_execution_reservations").Count(&reserved).Error; err != nil {
		t.Fatal(err)
	}
	retired, err := repo.GetTransaction(row.ID)
	if err != nil || !retired.TransactionComplete || reserved != 0 {
		t.Fatalf("admission still active: %v %d %v", retired, reserved, err)
	}
}

func TestBisqPostgresHedgesBoughtBTCAfterDeadline(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := context.Background()
	quote := insertBisqQuote(t, repo)
	row, err := repo.AcceptBisqQuote(ctx, quote.ID, "key", buildBisqTestRow)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := repo.ClaimBisqRun(ctx, row.ID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	begin := func(kind string) error {
		_, err := repo.BeginBisqAction(ctx, *lease, BisqAction{Kind: kind, ExternalKey: kind + "-key", Request: json.RawMessage(`{}`)})
		return err
	}
	if err := begin("spot_buy"); err != nil {
		t.Fatal(err)
	}
	if err := database.Exec("UPDATE bisq_execution_runs SET deadline_at=clock_timestamp()-interval '1 second' WHERE transaction_id=?", row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := begin("open_hedge"); !errors.Is(err, ErrBisqExpired) {
		t.Fatalf("hedge started for an unconfirmed buy: %v", err)
	}
	if err := repo.CompleteBisqAction(ctx, *lease, "spot_buy", json.RawMessage(`{"filled_btc":0.01}`)); err != nil {
		t.Fatal(err)
	}
	if err := begin("open_hedge"); err != nil {
		t.Fatalf("late hedge blocked: %v", err)
	}
	if err := begin("cex_withdraw"); !errors.Is(err, ErrBisqExpired) {
		t.Fatalf("late withdrawal started: %v", err)
	}
}

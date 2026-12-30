package db

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// parkedPostgres adds the production reservation tables to the shared harness.
func parkedPostgres(t *testing.T) (*TransactionRepository, *gorm.DB) {
	t.Helper()
	repo, database := bisqPostgres(t)
	if err := database.Exec(`CREATE TABLE offers(id BIGSERIAL PRIMARY KEY,exchange TEXT,offer_id TEXT);
 CREATE TABLE api_keys(id BIGINT PRIMARY KEY); INSERT INTO api_keys VALUES(1)`).Error; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"schema/30_submarine_swaps.sql", "migrations/20260916100000_robosats_execution_state.sql", "migrations/20260917090100_robosats_durable_admission.sql"} {
		raw, err := os.ReadFile("../../../dexUnifiedApi/db/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.Exec(string(raw)).Error; err != nil {
			t.Fatal(err)
		}
	}
	repo.WithTradeLimits(TradeLimits{Enabled: true, MaxTrades24h: 10, MaxBTC: .001, MinProfitMinor: 10, MaxTradeLossCents: 10000, MaxDailyLossCents: 10000})
	return repo, database
}

func mustExec(t *testing.T, database *gorm.DB, sql string, args ...any) {
	t.Helper()
	if err := database.Exec(sql, args...).Error; err != nil {
		t.Fatal(err)
	}
}

func insertParked(t *testing.T, repo *TransactionRepository, tx *Transaction) *Transaction {
	t.Helper()
	reason := "original reason"
	tx.Direction, tx.StatusReason = "bid", &reason
	if tx.Dex == "" {
		tx.Dex = DexHodlHodl
	}
	if err := repo.CreateTransaction(tx); err != nil {
		t.Fatal(err)
	}
	row, err := repo.GetTransaction(tx.ID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func admits(t *testing.T, repo *TransactionRepository) error {
	t.Helper()
	unlock, err := repo.BeginTrade(t.Context(), .0005)
	if err == nil {
		unlock()
	}
	return err
}

// A closed trade frees everything it reserved, keeps its evidence, and lets the
// next trade start once its statement is recorded.
func TestCloseParkedTradeFreesReservationsThenSettles(t *testing.T) {
	repo, database := parkedPostgres(t)
	ctx := t.Context()
	// The spot order was sent but never confirmed a fill.
	spot := json.RawMessage(`{"spot":{"order_id":"1","execution":{"filled_fiat":0}}}`)
	row := insertParked(t, repo, &Transaction{Status: StatusCexTradeflowNeedsReview, FiatAmount: 50, FiatCurrency: "EUR",
		TradeMode: "hedgeless_double_collateral", BTCPoolRefillStatus: "needs_review", CexTransactionDetails: spot})
	quote := insertBisqQuote(t, repo)
	mustExec(t, database, `INSERT INTO bisq_execution_runs(transaction_id,quote_id,request_key,stage,deadline_at) VALUES(?,?,'k','review_required',now())`, row.ID, quote.ID)
	mustExec(t, database, `INSERT INTO bisq_execution_reservations(resource,transaction_id) VALUES('lnd-pool',?)`, row.ID)
	mustExec(t, database, `INSERT INTO robosats_trade_sessions(transaction_id,credential_id,coordinator_id,order_id,phase) VALUES(?,1,'lake','42','escrow_locked')`, row.ID)
	mustExec(t, database, `INSERT INTO execution_quotes(id,exchange,offer_id,payment_method,input_unit,input_amount,fiat_amount,btc_amount,max_bond_sat,max_escrow_sat,bond_fee_sat,escrow_fee_sat,route,expires_at)
		VALUES(?,'robosats','42','SEPA','fiat',50,50,0.0005,1,1,1,1,'{}',now())`, quote.ID)
	mustExec(t, database, `INSERT INTO robosats_execution_jobs(transaction_id,quote_id,order_data,state) VALUES(?,?,'{}','needs_review')`, row.ID, quote.ID)
	mustExec(t, database, `INSERT INTO liquidity_reservations(id,trade_id,state,expires_at) VALUES('trade-1',?,'active',now()+interval '1 hour')`, row.ID)
	mustExec(t, database, `INSERT INTO submarine_swaps(id,trade_id,state,lightning_output_sat,lockup_amount_sat) VALUES('s1',?,'needs_review',1,1)`, row.ID)

	closed, err := repo.CloseParkedTrade(ctx, row, "kili", "sold the BTC on Kraken")
	if err != nil {
		t.Fatal(err)
	}
	meta, err := ParseDexOfferCreation(closed.DexOfferCreation)
	if err != nil || len(meta.ReviewResolutions) != 1 {
		t.Fatalf("audit record missing: %+v %v", meta.ReviewResolutions, err)
	}
	audit := meta.ReviewResolutions[0]
	if !closed.TransactionComplete || closed.Status != StatusCexTradeflowNeedsReview || closed.BTCPoolRefillStatus != "restored" ||
		len(closed.CexTransactionDetails) == 0 || audit.Operator != "kili" || audit.Action != ReviewClose || audit.PreviousReason != "original reason" {
		t.Fatalf("closed row %+v audit %+v", closed, audit)
	}
	var reserved bool
	if err := database.Raw("SELECT " + reservationSQL).Row().Scan(&reserved); err != nil || reserved {
		t.Fatalf("still reserved: %v %v", reserved, err)
	}
	if jobs, err := repo.RoboSatsJobs(ctx); err != nil || len(jobs) != 0 {
		t.Fatalf("RoboSats worker still owns the trade: %+v %v", jobs, err)
	}

	if err := admits(t, repo); err == nil || !strings.Contains(err.Error(), "settlement") {
		t.Fatalf("admitted before the statement: %v", err)
	}
	var zero, loss int64 = 0, -12
	in := SettlementInput{Reference: "manual-1", FiatCredit: &zero, SpotDebit: &zero, HedgeNet: &loss, InventoryNet: &zero, OtherFees: &zero, Reconciled: true}
	if got, err := repo.RecordSettlement(ctx, row.ID, "kili", in); err != nil || got.Net != -12 {
		t.Fatalf("statement for a closed trade: %+v %v", got, err)
	}
	if err := admits(t, repo); err != nil {
		t.Fatalf("still blocked after close and statement: %v", err)
	}
	if _, err := repo.CloseParkedTrade(ctx, closed, "kili", "again"); err == nil {
		t.Fatal("closed twice")
	}
}

func TestCloseParkedTradeRefusesActiveOrChangedTrades(t *testing.T) {
	repo, database := parkedPostgres(t)
	ctx := t.Context()
	row := insertParked(t, repo, &Transaction{Status: StatusTransactionNeedsReview})
	quote := insertBisqQuote(t, repo)
	mustExec(t, database, `INSERT INTO execution_quotes(id,exchange,offer_id,payment_method,input_unit,input_amount,fiat_amount,btc_amount,max_bond_sat,max_escrow_sat,bond_fee_sat,escrow_fee_sat,route,expires_at)
		VALUES(?,'robosats','42','SEPA','fiat',50,50,0.0005,1,1,1,1,'{}',now())`, quote.ID)
	mustExec(t, database, `INSERT INTO robosats_execution_jobs(transaction_id,quote_id,order_data) VALUES(?,?,'{}')`, row.ID, quote.ID)
	refuse := func(want error, why string) {
		t.Helper()
		if _, err := repo.CloseParkedTrade(ctx, row, "kili", "x"); !errors.Is(err, want) {
			t.Fatalf("%s: %v", why, err)
		}
	}
	refuse(ErrTradeStillActive, "RoboSats job admitted but not started")
	mustExec(t, database, `UPDATE robosats_execution_jobs SET state='needs_review'`)
	mustExec(t, database, `INSERT INTO submarine_swaps(id,trade_id,state,lightning_output_sat,lockup_amount_sat) VALUES('s1',?,'refund_pending',1,1)`, row.ID)
	refuse(ErrTradeStillActive, "swap being refunded")
	mustExec(t, database, `UPDATE submarine_swaps SET state='refunded'`)
	mustExec(t, database, `INSERT INTO bisq_execution_runs(transaction_id,quote_id,request_key,stage,deadline_at) VALUES(?,?,'k','funding_initiated',now())`, row.ID, quote.ID)
	refuse(ErrTradeStillActive, "Bisq run in progress")
	mustExec(t, database, `UPDATE bisq_execution_runs SET stage='taken'`)

	unlock, err := repo.LockExecution(ctx)
	if err != nil {
		t.Fatal(err)
	}
	refuse(ErrExecutionBusy, "worker holds the execution lock")
	unlock()

	// A hedge logged after the hedge check changes updated_at.
	fresh, _ := repo.GetTransaction(row.ID)
	if err := repo.UpdateTransaction(fresh); err != nil {
		t.Fatal(err)
	}
	refuse(ErrStaleTransaction, "trade changed after the check")
	row, _ = repo.GetTransaction(row.ID)
	if _, err := repo.CloseParkedTrade(ctx, row, "kili", "x"); err != nil {
		t.Fatal(err)
	}

	running := insertParked(t, repo, &Transaction{Status: StatusDexPositionTaken})
	if _, err := repo.CloseParkedTrade(ctx, running, "kili", "x"); !errors.Is(err, ErrNotParked) {
		t.Fatalf("closed a running trade: %v", err)
	}
}

func TestParkedForReview(t *testing.T) {
	for _, tc := range []struct {
		tx   Transaction
		want bool
	}{
		{Transaction{Status: StatusTransactionNeedsReview}, true},
		{Transaction{Status: StatusTransactionNeedsReview, TransactionComplete: true}, false},
		{Transaction{Status: StatusDexFiatHasArrived}, false},
		{Transaction{Status: StatusDexPositionReleased}, false},
		{Transaction{Status: StatusDexPositionReleased, TradeMode: "hedgeless_double_collateral", BTCPoolRefillStatus: "needs_review", TransactionComplete: true}, true},
		// The buyer can still pay, so the DEX sale has to finish first.
		{Transaction{Status: StatusDexPositionTaken, TradeMode: "hedgeless_double_collateral", BTCPoolRefillStatus: "needs_review"}, false},
	} {
		if got := ParkedForReview(&tc.tx); got != tc.want {
			t.Errorf("%s complete=%t refill=%q: parked=%t", tc.tx.Status, tc.tx.TransactionComplete, tc.tx.BTCPoolRefillStatus, got)
		}
	}
}

func TestResumeRelease(t *testing.T) {
	repo, database := parkedPostgres(t)
	ctx := t.Context()
	setupManualAccount(t, repo)
	raw, _ := MarshalDexOfferCreation(DexOfferMeta{
		TradeflowOrder: json.RawMessage(`{"fiat_account_id":10}`),
		Execution:      map[string]any{"exchange": "hodlhodl", "contract_id": "C1"},
		ReleaseIntent:  &VenueIntent{Exchange: "hodlhodl", Reference: "C1", StartedAt: time.Now()},
	})
	evidence, _ := json.Marshal(ManualFiatEvidence{AccountID: 10, Source: ManualFiatSource, Operator: "kili", Timestamp: time.Now().UTC()})
	park := func() *Transaction {
		row := insertParked(t, repo, &Transaction{Status: StatusTransactionNeedsReview, PaymentMethod: "SEPA", DexOfferCreation: raw})
		mustExec(t, database, `UPDATE transactions SET dex_fiat_arrival=? WHERE id=?`, string(evidence), row.ID)
		row, _ = repo.GetTransaction(row.ID)
		return row
	}

	got, err := repo.ResumeRelease(ctx, park(), "kili", "")
	if err != nil {
		t.Fatal(err)
	}
	meta, _ := ParseDexOfferCreation(got.DexOfferCreation)
	if got.Status != StatusDexFiatHasArrived || got.StatusReason != nil || meta.ReleaseIntent != nil || meta.ContractID() != "C1" ||
		len(meta.ReviewResolutions) != 1 || meta.ReviewResolutions[0].Action != ReviewResumeRelease {
		t.Fatalf("resumed row %+v meta %+v", got, meta)
	}
	if ids, err := repo.ListReleasePendingTransactionIDs(ctx); err != nil || len(ids) != 1 || ids[0] != got.ID {
		t.Fatalf("release worker does not see the trade: %v %v", ids, err)
	}

	// The receiving account changed, so the old confirmation is void.
	changed := park()
	mustExec(t, database, `UPDATE payment_methods SET account_id=11`)
	if got, err := repo.ResumeRelease(ctx, changed, "kili", ""); err != nil || got.Status != StatusDexPositionTaken {
		t.Fatalf("invalid evidence: %+v %v", got, err)
	}

	unpaid := insertParked(t, repo, &Transaction{Status: StatusTransactionNeedsReview, DexOfferCreation: raw})
	if _, err := repo.ResumeRelease(ctx, unpaid, "kili", ""); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("resumed a trade without fiat: %v", err)
	}
}

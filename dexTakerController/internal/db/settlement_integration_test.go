package db

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func setupReservationTables(t *testing.T, repo *TransactionRepository) {
	t.Helper()
	if err := repo.db.Exec(`CREATE TABLE robosats_trade_sessions(reservation_active boolean);
 CREATE TABLE liquidity_reservations(state text,expires_at timestamptz);
 CREATE TABLE submarine_swaps(state text)`).Error; err != nil {
		t.Fatal(err)
	}
}

func TestRealizedLossLimitsAndUnreconciledTrades(t *testing.T) {
	repo, database := bisqPostgres(t)
	setupReservationTables(t, repo)
	ctx := t.Context()
	limits := TradeLimits{Enabled: true, MaxTrades24h: 10, MaxBTC: .001, MinProfitMinor: 10, MaxTradeLossCents: 100, MaxDailyLossCents: 150}
	repo.WithTradeLimits(limits)
	admit := func(want bool) {
		t.Helper()
		unlock, err := repo.BeginTrade(ctx, .0005)
		if err == nil {
			unlock()
		}
		if (err == nil) != want {
			t.Fatalf("expected admission %v, got %v", want, err)
		}
	}
	var credit, debit, zero int64 = 5000, 5075, 0
	input := SettlementInput{Reference: "statement-1", FiatCredit: &credit, SpotDebit: &debit, HedgeNet: &zero, InventoryNet: &zero, OtherFees: &zero, Reconciled: true}
	for i := range 2 {
		tx := Transaction{Direction: "bid", Dex: DexHodlHodl, FiatAmount: 50, FiatCurrency: "EUR", Status: StatusDexPositionReleased, TradeMode: "hedgefull_single_collateral", CreatedAt: time.Now().Add(-30 * time.Hour)}
		if err := repo.CreateTransaction(&tx); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.RecordSettlement(ctx, tx.ID, "operator", input); err == nil {
			t.Fatal("accepted unsettled trade")
		}
		tx.TransactionComplete = true
		if err := repo.UpdateTransaction(&tx); err != nil {
			t.Fatal(err)
		}
		admit(false)
		if a, e := repo.ExposureAges(ctx); e != nil || a["unsettled"] < 86400 {
			t.Fatalf("missing age: %v %v", a, e)
		}
		if i == 0 {
			stats, err := repo.GetPnlStats()
			if err != nil || stats["total_pnl"] != nil {
				t.Fatalf("reported unknown as zero: %v %v", stats, err)
			}
		} else {
			input.Reference = "statement-2"
		}
		for range 2 {
			result, err := repo.RecordSettlement(ctx, tx.ID, "operator", input)
			if err != nil || result.Net != -75 {
				t.Fatalf("wrong statement: %+v %v", result, err)
			}
		}
		if _, err := repo.RecordSettlement(ctx, tx.ID, "other", input); err == nil {
			t.Fatal("allowed overwrite")
		}
		admit(i == 0)
	}
	stats, err := repo.GetPnlStats()
	if err != nil || stats["total_pnl"] != -1.5 {
		t.Fatalf("stats %v %v", stats, err)
	}
	limits.MaxDailyLossCents = 500
	limits.MaxTradeLossCents = 75
	repo.WithTradeLimits(limits)
	admit(false)
	if err := database.Exec("UPDATE transactions SET realized_at=now()-interval '25 hours'").Error; err != nil {
		t.Fatal(err)
	}
	admit(true)
	if err := database.Exec("UPDATE transactions SET realized_settlement=realized_settlement - 'net_eur_cents'").Error; err != nil {
		t.Fatal(err)
	}
	admit(false)
	stats, err = repo.GetPnlStats()
	if err != nil || stats["total_pnl"] != nil {
		t.Fatalf("included corrupt receipt in P&L: %v %v", stats, err)
	}
}

func TestNoSettlementForUnsubmittedTrade(t *testing.T) {
	repo, _ := bisqPostgres(t)
	tx := Transaction{Direction: "bid", Dex: DexHodlHodl, Status: StatusHedgelessPreparationFailed, TransactionComplete: true}
	if err := repo.CreateTransaction(&tx); err != nil {
		t.Fatal(err)
	}
	var zero int64
	in := SettlementInput{Reference: "unused-1", FiatCredit: &zero, SpotDebit: &zero, HedgeNet: &zero, InventoryNet: &zero, OtherFees: &zero, Reconciled: true}
	if _, err := repo.RecordSettlement(t.Context(), tx.ID, "operator", in); err == nil {
		t.Fatal("accepted statement for pre-submission abort")
	}
}

func TestWalletGuardBetweenWorkerTicks(t *testing.T) {
	repo, database := bisqPostgres(t)
	ctx := t.Context()
	check := func(want bool) {
		t.Helper()
		unlock, err := repo.BeginWalletOperation(ctx)
		if err == nil {
			unlock()
		}
		if (err == nil) != want {
			t.Fatalf("expected wallet available %v, got %v", want, err)
		}
	}
	check(false)
	exec := func(sql string) {
		t.Helper()
		if err := database.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	setupReservationTables(t, repo)
	check(true)
	exec("INSERT INTO transactions(id,status,transaction_complete) VALUES (10,'DexPositionTaken',false)")
	check(false)
	exec("UPDATE transactions SET transaction_complete=true,trade_mode='hedgeless_double_collateral',btc_pool_refill_status='needs_review'")
	check(false)
	exec("UPDATE transactions SET btc_pool_refill_status='restored'; INSERT INTO robosats_trade_sessions VALUES(true)")
	check(false)
	exec("UPDATE robosats_trade_sessions SET reservation_active=false; INSERT INTO submarine_swaps VALUES ('funded')")
	check(false)
	exec("UPDATE submarine_swaps SET state='completed'")
	check(true)
}

func TestHedgelessSettlementUsesRefillCostForLossLimits(t *testing.T) {
	r, _ := bisqPostgres(t)
	setupReservationTables(t, r)
	r.WithTradeLimits(TradeLimits{Enabled: true, MaxBTC: .001, MaxTrades24h: 10, MinProfitMinor: 10, MaxTradeLossCents: 100, MaxDailyLossCents: 500})
	tx := Transaction{Direction: "bid", Dex: DexBisq, Status: StatusDexPositionReleased, FiatAmount: 50, FiatCurrency: "EUR", TradeMode: "hedgeless_double_collateral", TransactionComplete: true, BTCPoolRefillStatus: "restored",
		BTCPoolRefillDetails: json.RawMessage(`{"attempts":[{"attempt":1,"spot":{"execution":{"filled_fiat":52,"filled_btc":0.0008}}}]}`)}
	if err := r.CreateTransaction(&tx); err != nil {
		t.Fatal(err)
	}
	var credit, debit, zero int64 = 5000, 4900, 0
	in := SettlementInput{Reference: "trial-01", FiatCredit: &credit, SpotDebit: &debit, HedgeNet: &zero, InventoryNet: &zero, OtherFees: &zero, Reconciled: true}
	if _, err := r.RecordSettlement(t.Context(), tx.ID, "operator", in); err == nil {
		t.Fatal("understated refill cost was accepted")
	}
	debit = 5200
	s, err := r.RecordSettlement(t.Context(), tx.ID, "operator", in)
	if err != nil || s.Net != -200 {
		t.Fatalf("settlement = %+v, %v", s, err)
	}
	if unlock, err := r.BeginTrade(t.Context(), .0005); err == nil {
		unlock()
		t.Fatal("new trade admitted above single-loss limit")
	} else if !strings.Contains(err.Error(), "realized loss limit") {
		t.Fatal(err)
	}
}

func TestRecordedSpotDebitIncludesEveryFillAndEURFee(t *testing.T) {
	tx := Transaction{FiatCurrency: "EUR", CexTransactionDetails: json.RawMessage(`{"spot":{"execution":{"filled_fiat":10,"fees":[{"asset":"EUR","amount":0.2}]}}}`),
		BTCPoolRefillDetails: json.RawMessage(`{"attempts":[{"spot":{"execution":{"filled_fiat":40,"fees":[{"asset":"btc","amount":0.1},{"asset":"eur","amount":0.005}]}}},{"spot":{"execution":{"filled_fiat":1}}}]}`)}
	if cents, err := recordedSpotDebit(&tx); err != nil || cents != 5121 {
		t.Fatalf("debit=%d err=%v", cents, err)
	}
	tx.BTCPoolRefillDetails = json.RawMessage(`{"attempts":[{"nothing_bought":"expired","spot":{"execution":{"filled_fiat":0}}},{"nothing_bought":"not sent"},{"spot":{"execution":{"filled_fiat":40}}}]}`)
	if cents, err := recordedSpotDebit(&tx); err != nil || cents != 5020 {
		t.Fatalf("empty attempts changed the debit: %d %v", cents, err)
	}
	tx.TradeMode = "hedgeless_double_collateral"
	tx.Status = StatusDexPositionReleased
	for _, raw := range []string{"", "null", "{", `{"attempts":[{}]}`, `{"attempts":[{"nothing_bought":"expired"}]}`, `{"attempts":[{"spot":{"execution":{"filled_fiat":-1}}}]}`} {
		tx.BTCPoolRefillDetails = json.RawMessage(raw)
		if _, err := recordedSpotDebit(&tx); err == nil {
			t.Fatalf("accepted invalid refill: %q", raw)
		}
	}
}

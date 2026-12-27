package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/db"
	"dexTakerController/internal/testdb"
	"dexTakerController/internal/tradeflow"
)

func TestRegisteredRecoveryAndSettlement(t *testing.T) {
	database := testdb.Open(t)
	if err := database.AutoMigrate(&db.Transaction{}); err != nil {
		t.Fatal(err)
	}
	repo := db.NewTransactionRepository(database)
	tx := db.Transaction{ID: 5, Direction: "bid", Dex: db.DexHodlHodl, Status: db.StatusDexPositionReleased, FiatAmount: 10, FiatCurrency: "EUR", TransactionComplete: true}
	if err := database.Create(&tx).Error; err != nil {
		t.Fatal(err)
	}
	s := NewServer(":0", repo).WithTradeFlow(tradeflow.New(nil, repo)).WithInternalSecret("test")
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	call := func(method, path, body, operator string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/transactions/5/"+path, strings.NewReader(body))
		req.Header.Set("X-Internal-Secret", "test")
		if operator != "" {
			req.Header.Set(OperatorHeader, operator)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		s.internalSecretMiddleware(mux).ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	call("GET", "recovery", "", "unknown", 400)
	call("GET", "recovery", "", "john", 200)
	body := `{"reference":"ledger-005","fiat_credit_eur_cents":1000,"spot_debit_eur_cents":900,"hedge_net_eur_cents":-20,"inventory_net_eur_cents":0,"other_fees_eur_cents":15,"all_balances_reconciled":true}`
	call("POST", "settlement", body, "", 400)
	call("POST", "settlement", body, "unknown", 400)
	call("POST", "settlement", body, "john", 200)
	call("POST", "settlement", body, "john", 200)
	call("POST", "settlement", body, "jane", 409)
	row, err := repo.GetTransaction(tx.ID)
	if err != nil || row.TotalTransactionPnl == nil || *row.TotalTransactionPnl != .65 || row.RealizedAt == nil {
		t.Fatalf("invalid ledger %v %v", row, err)
	}
}

func TestWalletGuardFailsClosed(t *testing.T) {
	s := &Server{}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	for _, tc := range []struct {
		cap          string
		amount, rate int64
		want         int
	}{
		{"0", 1, 1, 403}, {"1000", 1001, 1, 403}, {"1000", 1000, 3, 403}, {"1000", 1000, 1, 409},
	} {
		t.Setenv("MAX_MANUAL_WALLET_SATS", tc.cap)
		t.Setenv("MAX_MANUAL_FEE_SAT_VBYTE", "2")
		w := httptest.NewRecorder()
		if release, _ := s.guardWallet(w, r, tc.amount, tc.rate); release != nil || w.Code != tc.want {
			t.Fatalf("guard %v: %d", tc, w.Code)
		}
	}
}

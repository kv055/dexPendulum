package cexaccount

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"dexTakerController/internal/db"
	lnd "dexTakerController/internal/wallethub"
)

func TestWithdrawalEnforcesAdmittedKeyAndFee(t *testing.T) {
	var fee atomic.Int64
	fee.Store(1000)
	var sends atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-MBX-APIKEY") != "testA" {
			t.Error("switched keys")
		}
		switch r.URL.Path {
		case "/sapi/v1/capital/config/getall":
			fmt.Fprintf(w, `[{"coin":"BTC","withdrawAllEnable":true,"networkList":[{"network":"BTC","withdrawEnable":true,"busy":false,"withdrawMin":"0.0001","withdrawMax":"10","withdrawIntegerMultiple":"0.00000001","withdrawFee":"%.8f"}]}]`, float64(fee.Load())/1e8)
		case "/sapi/v1/localentity/questionnaire-requirements":
			fmt.Fprint(w, `{"questionnaireCountryCode":"NIL"}`)
		case "/sapi/v1/capital/withdraw/apply":
			sends.Add(1)
			fmt.Fprint(w, `{"id":"test"}`)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()
	a := db.APIKey{ID: 1, APIKey: "testA", APISecret: "fake", Permissions: []byte(`{"withdraw":"granted","spot_trading":"granted"}`)}
	b := a
	b.ID = 2
	b.APIKey = "testB"
	repo := &mutableCredRepo{keys: map[string][]db.APIKey{"Binance": {a}}}
	svc := NewService(repo, Config{BinanceBaseURL: srv.URL}).WithLND(&lnd.Client{})
	if err := svc.CheckBinanceWithdrawal(t.Context(), .0008, 0, .00001); err != nil {
		t.Fatal(err)
	}
	binding, err := svc.BindSpot(t.Context(), "binance", .00001)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.WithdrawSpotToLND(t.Context(), "Binance", .0008, "bc1qtest", "unbound"); err == nil {
		t.Fatal("allowed unbound withdrawal")
	}
	ctx := WithSpotBinding(t.Context(), binding)
	fee.Store(5000)
	if err := svc.CheckBinanceWithdrawal(t.Context(), .0008, 0, .00001); err == nil {
		t.Fatal("expected preview rejection")
	}
	_, err = svc.WithdrawSpotToLND(ctx, "Binance", .0008, "bc1qtest", "test1")
	if err == nil {
		t.Fatal("sent despite fee increase")
	}
	fee.Store(1000)

	repo.keys["Binance"] = []db.APIKey{b}
	_, err = svc.WithdrawSpotToLND(ctx, "Binance", .0008, "bc1qtest", "test2")
	if err == nil {
		t.Fatal("used rotated key")
	}
	if sends.Load() != 0 {
		t.Errorf("%d withdrawals sent", sends.Load())
	}
	repo.keys["Binance"] = []db.APIKey{b, a}
	if _, err := svc.WithdrawSpotToLND(ctx, "Binance", .0008, "bc1qtest", "test3"); err != nil || sends.Load() != 1 {
		t.Fatalf("expected one send on original account: %v", err)
	}
}

func TestBindSpotRequiresSameVerifiedBinanceUID(t *testing.T) {
	var same atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/account" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		uid := 42
		if r.Header.Get("X-MBX-APIKEY") == "withdraw" && !same.Load() {
			uid = 43
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"uid":%d,"balances":[]}`, uid)
	}))
	defer srv.Close()
	keys := []db.APIKey{{APIKey: "spot", APISecret: "fake", Permissions: []byte(`{"spot_trading":"granted"}`)}, {APIKey: "withdraw", APISecret: "fake", Permissions: []byte(`{"withdraw":"granted"}`)}}
	svc := NewService(&mutableCredRepo{keys: map[string][]db.APIKey{"Binance": keys}}, Config{BinanceBaseURL: srv.URL})
	if _, err := svc.BindSpot(t.Context(), "binance", .00001); err == nil {
		t.Fatal("accepted different UIDs")
	}
	same.Store(true)
	if _, err := svc.BindSpot(t.Context(), "binance", .00001); err != nil {
		t.Fatal(err)
	}
}

func TestSubmissionRequiresRecordedCredentialsAndStableID(t *testing.T) {
	svc := &Service{}
	p := PreTradeParams{Provider: "binance", FiatCurrency: "EUR", RequiredCapital: 50, SpotClientOrderID: "recorded-1"}
	if _, err := svc.MarketBuyBTC(t.Context(), .0001, p); !errors.Is(err, ErrSpotNotSubmitted) {
		t.Fatalf("unbound buy: %v", err)
	}
	ctx := WithSpotBinding(t.Context(), &SpotBinding{Provider: "Binance", SpotKey: "s", WithdrawalKey: "w"})
	p.SpotClientOrderID = ""
	if _, err := svc.MarketBuyBTCForRefill(ctx, .0001, p); !errors.Is(err, ErrSpotNotSubmitted) {
		t.Fatalf("refill without id: %v", err)
	}
}

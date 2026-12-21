package robosats

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNativeQuoteUsesCoordinatorPriceAndIncludesSellerFee(t *testing.T) {
	var p Position
	raw := `{"id":42,"status":1,"type":0,"currency":2,"has_range":true,"min_amount":"50","max_amount":"200","payment_method":"SEPA","price_now":"100000","bond_size":"3","expires_at":"2030-01-01T00:00:00Z"}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	q, err := quoteFromPosition(&p, QuoteInput{OrderID: "42", CoordinatorID: "coord", Amount: "100", Unit: "fiat", Currency: "EUR", PaymentMethod: "SEPA"}, "0.001", "node", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if q.PrincipalSat != 100000 || q.MaxBondSat != 3000 || q.MaxEscrowSat != 100100 {
		t.Fatalf("unexpected caps: %+v", q)
	}
	p.Status = StatusPaused
	if _, err = quoteFromPosition(&p, QuoteInput{OrderID: "42"}, "0.001", "node", time.Now()); err == nil {
		t.Fatal("paused order quoted")
	}
}

func TestDecimalRejectsNonDecimalInput(t *testing.T) {
	for _, s := range []string{"NaN", "Inf", "1/2", "1e8", "-1", ""} {
		if _, err := decimal(s); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
}

func TestRoboSatsQuoteAndTakeUseNativeOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/robot/":
			_, _ = w.Write([]byte(`{}`))
		case "/api/info/":
			_ = json.NewEncoder(w).Encode(map[string]any{"network": "mainnet", "node_id": strings.Repeat("a", 66), "taker_fee": 0.001})
		case "/api/order/":
			if r.URL.Query().Get("order_id") != "42" {
				t.Errorf("unexpected order URL: %s", r.URL)
			}
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"id":42,"type":0,"status":3,"is_taker":true,"is_seller":true}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":42,"status":1,"type":0,"currency":2,"has_range":true,"min_amount":"50","max_amount":"200","payment_method":"SEPA","price_now":"100000","bond_size":"3","expires_at":"2099-01-01T00:00:00Z"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := NewClient(Config{BaseURL: srv.URL})
	input := QuoteInput{CoordinatorID: "lake", OrderID: "lake:42", Amount: "100", Unit: "fiat", Currency: "EUR", PaymentMethod: "SEPA"}
	terms, err := client.Quote(context.Background(), input)
	if err != nil || terms.OrderID != "42" || terms.CoordinatorID != "lake" {
		t.Fatalf("quote %+v: %v", terms, err)
	}
	pos, err := client.TakeOfferWithAmount(context.Background(), terms.OrderID, terms.FiatAmount)
	if err != nil || pos.ID != "42" || !pos.IsTaker {
		t.Fatalf("take %+v: %v", pos, err)
	}
	input.OrderID = "temple:42"
	if _, err := client.Quote(context.Background(), input); err == nil {
		t.Fatal("cross-coordinator quote accepted")
	}
	req := reviewRequest()
	req.Terms = terms
	if err := validateTakeRequest(req); err == nil {
		t.Fatal("cross-coordinator take accepted")
	}
}

func TestRoboSatsConfigurationCannotRedirectFederatedOrder(t *testing.T) {
	endpoints := DefaultCoordinatorURLs
	registry, err := MergeFederation(RegistryFromOnions(endpoints), []byte(`{"LakeBitcoin":{"federated":true,"shortAlias":"lake","mainnet":{"onion":"`+endpoints[0]+`"}}}`))
	if err != nil || registry["lake"] != endpoints[0] || registry["LakeBitcoin"] != endpoints[0] {
		t.Fatalf("registry %v: %v", registry, err)
	}
	conflicts := AddConfiguredCoordinators(registry, "lake="+endpoints[1]+",other="+endpoints[0], "")
	if len(conflicts) != 1 || registry["lake"] != "" || registry["other"] != endpoints[0] {
		t.Fatalf("unexpected alias binding: %v conflicts %v", registry, conflicts)
	}
}

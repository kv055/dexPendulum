package kraken

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/exchangeconnectors/cex"
)

var testSecret = base64.StdEncoding.EncodeToString([]byte("secret"))

// Only a documented refusal may allow a second order. Everything else stays unknown.
func TestKrakenRefusals(t *testing.T) {
	for reply, refused := range map[string]bool{
		"EOrder:Insufficient funds":          true,
		"EFunding:Unknown withdraw key":      false,
		"EFunding:Invalid amount":            true,
		"EGeneral:Permission denied":         true,
		"EAPI:Rate limit exceeded":           true,
		"EGeneral:Internal error":            false,
		"EService:Unavailable":               false,
		"EService:Timeout":                   false,
		"EGeneral:Invalid arguments:volume":  true,
		"EOrder:Duplicate client order ID":   false,
		"EDatabase:Something not documented": false,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": []string{reply}, "result": map[string]any{}})
		}))
		client := NewClient(srv.URL, "outcome-key", testSecret)
		_, buy := client.BuyWithOptions(t.Context(), "XBTEUR", .001, 50000, 1, "tf-1-s1")
		_, transfer := client.Withdraw(t.Context(), WithdrawRequest{Asset: "XBT", Key: "wallet", Address: "bc1qtest", Amount: "0.001"})
		srv.Close()
		for step, err := range map[string]error{"buy": buy, "transfer": transfer} {
			if err == nil || errors.Is(err, cex.ErrRefused) != refused {
				t.Errorf("%s, %q: want refused=%t, got %v", step, reply, refused, err)
			}
		}
	}
}

func TestKrakenFuturesRefusals(t *testing.T) {
	placed := func(status string) string { return `{"result":"success","sendStatus":{"status":"` + status + `"}}` }
	for _, tc := range []struct {
		status  int
		body    string
		refused bool
	}{
		{200, placed("insufficientAvailableFunds"), true},
		{200, placed("clientOrderIdAlreadyExist"), false},
		{200, placed("placed"), false}, // No order ID.
		{200, placed("somethingNew"), false},
		{200, `{"result":"error","error":"apiLimitExceeded"}`, true},
		{200, `{"result":"error","error":"Server Error"}`, false},
		{500, `{"result":"error","error":"Server Error"}`, false},
		{401, `{"result":"error","error":"authenticationError"}`, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := NewFuturesClientWithBaseURL(srv.URL, "k", testSecret).PlaceOrder(t.Context(), "PF_XBTEUR", "short", .01, "tf-1-h1")
		srv.Close()
		if err == nil || errors.Is(err, cex.ErrRefused) != tc.refused || errors.Is(err, cex.ErrNotSent) {
			t.Errorf("HTTP %d %s: want refused=%t, got %v", tc.status, tc.body, tc.refused, err)
		}
	}
	if _, err := NewFuturesClient("k", testSecret).PlaceOrder(t.Context(), "PF_XBTEUR", "short", .00001, "tf-1-h1"); !errors.Is(err, cex.ErrNotSent) {
		t.Errorf("a size that Kraken does not offer is never sent, got %v", err)
	}
}

func TestKrakenHedgeWithoutAmountIsNotEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":"success","orders":[{"order":{"symbol":"PF_XBTEUR","orderId":"o1","cliOrdId":"tf-1-h1","side":"sell","quantity":0.01},"status":"CANCELLED"}]}`))
	}))
	defer srv.Close()
	if got, err := NewFuturesClientWithBaseURL(srv.URL, "k", testSecret).QueryOrder(t.Context(), "PF_XBTEUR", "", "tf-1-h1"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("a missing amount was read as %+v (%v)", got, err)
	}
}

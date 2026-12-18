package lnd

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestCreateRoutableInvoiceRequestsRouteHints(t *testing.T) {
	c := &Client{host: "https://lnd.test", httpClient: &http.Client{Transport: paymentRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/invoices" {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req["private"] != true || req["value_msat"] != float64(50_000_000) || req["expiry"] != float64(3600) {
			t.Fatalf("invoice request = %v; want private route hints", req)
		}
		return paymentResponse(200, `{"payment_request":"lnbc1","r_hash":"AAAA"}`), nil
	})}}
	resp, err := c.CreateRoutableInvoice(context.Background(), 50_000_000, "swap", 0)
	if err != nil || resp.PaymentRequest != "lnbc1" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestCreateInvoiceStaysPublicByDefault(t *testing.T) {
	c := &Client{host: "https://lnd.test", httpClient: &http.Client{Transport: paymentRoundTripper(func(r *http.Request) (*http.Response, error) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, present := req["private"]; present {
			t.Fatalf("plain invoices must not change behaviour: %v", req)
		}
		return paymentResponse(200, `{"payment_request":"lnbc1","r_hash":"AAAA"}`), nil
	})}}
	if _, err := c.CreateInvoice(context.Background(), 1000, "x", 60); err != nil {
		t.Fatal(err)
	}
}

func TestEstimateFeeRateConvertsAndRoundsUp(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int64
		bad  bool
	}{
		{`{"sat_per_kw":"253"}`, 2, false},   // LND relay floor 1.012 sat/vB -> 2
		{`{"sat_per_kw":"2500"}`, 10, false}, // exact
		{`{"sat_per_kw":"2501"}`, 11, false}, // rounds up
		{`{"sat_per_kw":"0"}`, 0, true},
		{`{"sat_per_kw":"abc"}`, 0, true},
	} {
		c := &Client{host: "https://lnd.test", httpClient: &http.Client{Transport: paymentRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Path != "/v2/wallet/estimatefee/2" {
				t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
			}
			return paymentResponse(200, tc.body), nil
		})}}
		got, err := c.EstimateFeeRate(context.Background(), 2)
		if tc.bad {
			if err == nil {
				t.Fatalf("%s: expected error", tc.body)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("%s: got %d err %v; want %d", tc.body, got, err, tc.want)
		}
	}
}

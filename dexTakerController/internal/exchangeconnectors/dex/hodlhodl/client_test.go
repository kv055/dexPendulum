package hodlhodl

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestServer starts an httptest server that routes HodlHodl-style paths
// and returns the canned responses registered in the handlers map.
func newTestServer(t *testing.T, handlers map[string]any) (*httptest.Server, *Client) {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, resp := range handlers {
		body, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("marshal handler response: %v", err)
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write(body)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "test-api-key")
	return srv, c
}

func TestGetOffer(t *testing.T) {
	_, c := newTestServer(t, map[string]any{
		"/api/v1/offers/offer123": map[string]any{
			"status": "success",
			"offer": map[string]any{
				"id":        "offer123",
				"status":    "active",
				"your_role": "seller",
				"title":     "Sell BTC for EUR",
			},
		},
	})

	offer, err := c.GetOffer(context.Background(), "offer123")
	if err != nil {
		t.Fatalf("GetOffer: %v", err)
	}
	if offer.ID != "offer123" {
		t.Errorf("got ID=%q, want offer123", offer.ID)
	}
	if offer.Status != "active" {
		t.Errorf("got Status=%q, want active", offer.Status)
	}
}

func TestIsOfferLive(t *testing.T) {
	tests := []struct {
		name     string
		status   string
		wantLive bool
	}{
		{"active offer", "active", true},
		{"paused offer", "paused", false},
		{"removed offer", "removed", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, c := newTestServer(t, map[string]any{
				"/api/v1/offers/o1": map[string]any{
					"status": "success",
					"offer":  map[string]any{"id": "o1", "status": tt.status},
				},
			})
			live, err := c.IsOfferLive(context.Background(), "o1")
			if err != nil {
				t.Fatalf("IsOfferLive: %v", err)
			}
			if live != tt.wantLive {
				t.Errorf("got live=%v, want %v", live, tt.wantLive)
			}
		})
	}
}

func TestGetContract(t *testing.T) {
	_, c := newTestServer(t, map[string]any{
		"/api/v1/contracts/c1": map[string]any{
			"status": "success",
			"contract": map[string]any{
				"id":        "c1",
				"status":    "in_progress",
				"your_role": "seller",
				"volume":    "0.05", "value": "3000",
			},
		},
	})

	contract, err := c.GetContract(context.Background(), "c1")
	if err != nil {
		t.Fatalf("GetContract: %v", err)
	}
	if contract.ID != "c1" {
		t.Errorf("got ID=%q, want c1", contract.ID)
	}
	if contract.Status != ContractInProgress {
		t.Errorf("got Status=%q, want %q", contract.Status, ContractInProgress)
	}
}

func TestIsContractCompleted(t *testing.T) {
	tests := []struct {
		name     string
		status   string
		wantDone bool
	}{
		{"completed", "completed", true},
		{"in_progress", "in_progress", false},
		{"paid", "paid", false},
		{"canceled", "canceled", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, c := newTestServer(t, map[string]any{
				"/api/v1/contracts/c1": map[string]any{
					"status":   "success",
					"contract": map[string]any{"id": "c1", "status": tt.status},
				},
			})
			done, err := c.IsContractCompleted(context.Background(), "c1")
			if err != nil {
				t.Fatalf("IsContractCompleted: %v", err)
			}
			if done != tt.wantDone {
				t.Errorf("got %v, want %v", done, tt.wantDone)
			}
		})
	}
}

func TestContractIsPaid(t *testing.T) {
	tests := []struct {
		name     string
		status   string
		wantPaid bool
	}{
		{"paid", "paid", true},
		{"completed", "completed", true},
		{"in_progress", "in_progress", false},
		{"pending", "pending", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, c := newTestServer(t, map[string]any{
				"/api/v1/contracts/c1": map[string]any{
					"status":   "success",
					"contract": map[string]any{"id": "c1", "status": tt.status},
				},
			})
			paid, err := c.ContractIsPaid(context.Background(), "c1")
			if err != nil {
				t.Fatalf("ContractIsPaid: %v", err)
			}
			if paid != tt.wantPaid {
				t.Errorf("got %v, want %v", paid, tt.wantPaid)
			}
		})
	}
}

func TestContractHasCounterparty(t *testing.T) {
	tests := []struct {
		name    string
		status  string
		wantHas bool
	}{
		{"pending — no counterparty", "pending", false},
		{"in_progress — has counterparty", "in_progress", true},
		{"paid — has counterparty", "paid", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, c := newTestServer(t, map[string]any{
				"/api/v1/contracts/c1": map[string]any{
					"status":   "success",
					"contract": map[string]any{"id": "c1", "status": tt.status},
				},
			})
			has, err := c.ContractHasCounterparty(context.Background(), "c1")
			if err != nil {
				t.Fatalf("ContractHasCounterparty: %v", err)
			}
			if has != tt.wantHas {
				t.Errorf("got %v, want %v", has, tt.wantHas)
			}
		})
	}
}

func TestAPIError(t *testing.T) {
	_, c := newTestServer(t, map[string]any{
		"/api/v1/offers/bad": map[string]any{
			"status":     "error",
			"error_code": "not_found",
		},
	})

	_, err := c.GetOffer(context.Background(), "bad")
	if err == nil {
		t.Fatal("expected error for API error response")
	}
}

func TestSearchOffers(t *testing.T) {
	_, c := newTestServer(t, map[string]any{
		"/api/v1/offers": map[string]any{
			"status": "success",
			"offers": []map[string]any{
				{"id": "o1", "side": "buy", "price": "95000", "currency_code": "EUR", "status": "active"},
				{"id": "o2", "side": "buy", "price": "96000", "currency_code": "EUR", "status": "active"},
			},
		},
	})

	offers, err := c.SearchOffers(context.Background(), OfferSearchFilters{
		Side:         "buy",
		CurrencyCode: "EUR",
	})
	if err != nil {
		t.Fatalf("SearchOffers: %v", err)
	}
	if len(offers) != 2 {
		t.Fatalf("got %d offers, want 2", len(offers))
	}
	if offers[0].Price != "95000" {
		t.Errorf("first offer price=%q, want 95000", offers[0].Price)
	}
}

func TestVerifySignatureKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The client first syncs its nonce clock with a HEAD request.
		if r.Method == http.MethodHead {
			return
		}
		if r.URL.Path != "/api/v1/contracts/verify_signature_key" {
			t.Fatalf("path = %s, want verify_signature_key", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-api-key" {
			t.Fatalf("missing authorization header")
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"nonce"`) || !strings.Contains(string(body), `"hmac"`) {
			t.Fatalf("missing signed request fields: %s", string(body))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success"})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "test-api-key")
	if err := client.VerifySignatureKey(context.Background(), "signature-key"); err != nil {
		t.Fatalf("VerifySignatureKey: %v", err)
	}
}

func TestCreateContract(t *testing.T) {
	_, c := newTestServer(t, map[string]any{
		"/api/v1/contracts": map[string]any{
			"status": "success",
			"contract": map[string]any{
				"id":     "ct1",
				"status": "pending",
			},
		},
	})

	contract, err := c.CreateContract(context.Background(), CreateContractParams{
		OfferID:                     "o1",
		OfferVersion:                "v1",
		PaymentMethodInstructionID:  "pmi1",
		PaymentMethodInstructionVer: "pmv1",
		Value:                       "1000",
	})
	if err != nil {
		t.Fatalf("CreateContract: %v", err)
	}
	if contract.ID != "ct1" {
		t.Errorf("got ID=%q, want ct1", contract.ID)
	}
	if contract.Status != ContractPending {
		t.Errorf("got Status=%q, want pending", contract.Status)
	}
}

func TestCreateContractForOffer(t *testing.T) {
	mux := http.NewServeMux()
	// Offer detail endpoint.
	offerBody, _ := json.Marshal(map[string]any{
		"status": "success",
		"offer": map[string]any{"id": "o1", "version": "v3", "status": "active",
			"payment_methods": []map[string]any{{"id": "pm-revolut", "name": "Revolut"}}},
	})
	mux.HandleFunc("/api/v1/offers/o1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(offerBody)
	})
	// Payment method instructions endpoint.
	pmiBody, _ := json.Marshal(map[string]any{
		"status": "success",
		"payment_method_instructions": []map[string]any{
			{"id": "pmi-1", "version": "pv1", "name": "Other account", "payment_method_id": "pm-sepa"},
			{"id": "pmi-42", "version": "pv1", "name": "My Bank Account", "payment_method_id": "pm-revolut"},
		},
	})
	mux.HandleFunc("/api/v1/payment_method_instructions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(pmiBody)
	})
	// Contracts endpoint — capture what was posted.
	var gotOfferID, gotPMI, gotValue string
	contractBody, _ := json.Marshal(map[string]any{
		"status": "success",
		"contract": map[string]any{
			"id":     "ct1",
			"status": "pending",
			"escrow": map[string]any{"address": "2N7e9vRXjiy1UyUcpZjjKbhQP7iEC2QB31t"},
		},
	})
	mux.HandleFunc("/api/v1/contracts", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var req map[string]map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			gotOfferID, _ = req["contract"]["offer_id"].(string)
			gotPMI, _ = req["contract"]["payment_method_instruction_id"].(string)
			gotValue, _ = req["contract"]["value"].(string)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(contractBody)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "test-key")

	contract, err := c.CreateContractForOffer(context.Background(), "o1", "1000", "pmi-42")
	if err != nil {
		t.Fatalf("CreateContractForOffer: %v", err)
	}
	if contract.ID != "ct1" {
		t.Errorf("got contract ID=%q, want ct1", contract.ID)
	}
	if gotOfferID != "o1" {
		t.Errorf("posted offer_id=%q, want o1", gotOfferID)
	}
	if gotPMI != "pmi-42" {
		t.Errorf("posted payment_method_instruction_id=%q, want pmi-42", gotPMI)
	}
	if gotValue != "1000" {
		t.Errorf("posted value=%q, want 1000", gotValue)
	}
}

func TestCreateContractForOfferRejectsUnsafeInstruction(t *testing.T) {
	var posted bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/offers/o1", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "offer": map[string]any{
			"id": "o1", "version": "v3", "payment_methods": []map[string]any{{"id": "pm-revolut"}},
		}})
	})
	mux.HandleFunc("/api/v1/payment_method_instructions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "payment_method_instructions": []map[string]any{
			{"id": "pmi-sepa", "version": "1", "name": "SEPA", "payment_method_id": "pm-sepa"},
		}})
	})
	mux.HandleFunc("/api/v1/contracts", func(w http.ResponseWriter, r *http.Request) { posted = true })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "test-key")

	for name, id := range map[string]string{"empty": "", "missing": "pmi-gone", "wrong method": "pmi-sepa"} {
		if _, err := c.CreateContractForOffer(context.Background(), "o1", "1000", id); err == nil {
			t.Errorf("%s instruction: contract created, want error", name)
		}
	}
	if posted {
		t.Fatal("a contract was created with an unsafe payment instruction")
	}
}

func TestAuthHeaderSent(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"offer":  map[string]any{"id": "x", "status": "active"},
		})
	}))
	t.Cleanup(srv.Close)

	c := NewClient(srv.URL, "my-secret-key")
	_, _ = c.GetOffer(context.Background(), "x")

	if gotAuth != "Bearer my-secret-key" {
		t.Errorf("got Authorization=%q, want 'Bearer my-secret-key'", gotAuth)
	}
}

func TestCreatePaymentMethodInstruction(t *testing.T) {
	var got map[string]map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/payment_method_instructions" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "payment_method_instruction": map[string]any{
			"id": "220", "version": "v1", "payment_method_id": "52", "name": "Payouts", "details": "Revolut @me",
		}})
	}))
	t.Cleanup(srv.Close)
	created, err := NewClient(srv.URL, "k").CreatePaymentMethodInstruction(context.Background(), "52", "Payouts", "Revolut @me")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != "220" {
		t.Fatalf("created = %+v", created)
	}
	body := got["payment_method_instruction"]
	if body["payment_method_id"] != float64(52) || body["name"] != "Payouts" || body["details"] != "Revolut @me" {
		t.Fatalf("posted %+v", body)
	}
}

// Live offers carry the trader's rating as text or null. Decoding it as a number
// once made every HodlHodl offer unreadable, so no offer could be taken.
func TestGetOfferReadsLiveTraderShape(t *testing.T) {
	for _, rating := range []string{`"0.93"`, `null`, `1.0`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"status":"success","offer":{"id":"o1","version":"4ueq","side":"buy","title":null,"description":null,
				"currency_code":"GBP","price":"29394.14","min_amount":"12.00","max_amount":"64.00",
				"payment_methods":[{"id":"52","type":"Online payment system","name":"Revolut"}],
				"trader":{"login":"x","rating":`+rating+`,"trades_count":20,"average_payment_time_minutes":33,"average_release_time_minutes":null}}}`)
		}))
		offer, err := NewClient(srv.URL, "").GetOffer(t.Context(), "o1")
		srv.Close()
		if err != nil || offer.Version != "4ueq" || offer.Price != "29394.14" || offer.Trader.TradesCount != 20 {
			t.Fatalf("rating %s: offer=%+v err=%v", rating, offer, err)
		}
	}
}

// HodlHodl checks a signature against the API key that sends the request. After a
// key change both must be the new key, or releases fail until a restart.
func TestSignedRequestsUseTheCurrentKey(t *testing.T) {
	signed := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return
		}
		var body struct{ Nonce, HMAC string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		mac := hmac.New(sha256.New, []byte("new-signature"))
		_, _ = mac.Write([]byte("new-key:" + body.Nonce))
		if r.Header.Get("Authorization") != "Bearer new-key" || body.HMAC != hex.EncodeToString(mac.Sum(nil)) {
			t.Errorf("%s: authorization=%q hmac=%q do not both use the new key", r.URL.Path, r.Header.Get("Authorization"), body.HMAC)
		}
		signed++
		_, _ = io.WriteString(w, `{"status":"success","contract":{"id":"c1"}}`)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "old-key").WithSignatureKey("old-signature").WithCredentialLoader(
		func(context.Context) (string, string, error) { return "new-key", "new-signature", nil })
	if _, err := c.ConfirmContract(t.Context(), "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SubmitReleaseTransaction(t.Context(), "c1", "00"); err != nil {
		t.Fatal(err)
	}
	if err := c.VerifySignatureKey(t.Context(), "new-signature"); err != nil {
		t.Fatal(err)
	}
	if signed != 3 {
		t.Fatalf("signed requests = %d, want 3", signed)
	}
}

// Only answers that say nothing about the contract may be asked for again.
func TestErrUnavailableMarksOnlyUnansweredRequests(t *testing.T) {
	status, body := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	c := NewClient(srv.URL, "key")
	for _, tc := range []struct {
		status      int
		body        string
		unavailable bool
	}{
		{429, `{"status":"error","error_code":"rate_limit_exceeded"}`, true},
		{503, `{"status":"error","error_code":"not_available"}`, true},
		{200, `<html>maintenance</html>`, true},
		{200, `{"status":"success","contract":{"id":"another"}}`, false},
		{200, `{"status":"error","error_code":"x"}`, false},
		{401, ``, false},
		{404, `{"status":"error","error_code":"not_found"}`, false},
	} {
		status, body = tc.status, tc.body
		if _, err := c.GetContract(t.Context(), "c1"); err == nil || errors.Is(err, ErrUnavailable) != tc.unavailable {
			t.Errorf("HTTP %d %s: err=%v, want unavailable=%v", tc.status, tc.body, err, tc.unavailable)
		}
	}
	srv.Close()
	if _, err := c.GetContract(t.Context(), "c1"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no connection: err=%v, want ErrUnavailable", err)
	}
}

package takerproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestForwardJSONPreservesPathQueryParams(t *testing.T) {
	var gotPath string
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	proxy := New(srv.URL)
	req := httptest.NewRequest(http.MethodGet, "/api/trading/accounts/1/cex/balances", nil)
	rec := httptest.NewRecorder()
	proxy.ForwardJSON(rec, req, "/api/cex/balances?provider=Binance")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotPath != "/api/cex/balances" {
		t.Fatalf("path = %q, want /api/cex/balances", gotPath)
	}
	if gotQuery != "provider=Binance" {
		t.Fatalf("query = %q, want provider=Binance", gotQuery)
	}
}

func TestForwardJSONMergesIncomingQueryParams(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	proxy := New(srv.URL)
	req := httptest.NewRequest(http.MethodGet, "/api/trading/accounts/1/cex/spot-trades?limit=25", nil)
	rec := httptest.NewRecorder()
	proxy.ForwardJSON(rec, req, "/api/cex/spot-trades?provider=Kraken")

	if gotQuery != "limit=25&provider=Kraken" && gotQuery != "provider=Kraken&limit=25" {
		t.Fatalf("query = %q, want provider and limit merged", gotQuery)
	}
}

func TestForwardJSONForwardsResponseBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"upstream failed"}`)
	}))
	t.Cleanup(srv.Close)

	proxy := New(srv.URL)
	req := httptest.NewRequest(http.MethodGet, "/api/trading/accounts/1/cex/deposit-addresses", nil)
	rec := httptest.NewRecorder()
	proxy.ForwardJSON(rec, req, "/api/cex/deposit-addresses?provider=Kraken")

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	body := strings.TrimSpace(rec.Body.String())
	if body != `{"error":"upstream failed"}` {
		t.Fatalf("body = %q", body)
	}
}

func TestForwardJSONForwardsAuthBodyAndValidationResponse(t *testing.T) {
	var gotSecret string
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSecret = r.Header.Get("X-Internal-Secret")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"unknown payment account field"}`)
	}))
	t.Cleanup(srv.Close)

	proxy := New(srv.URL).WithInternalSecret("monitor-secret")
	req := httptest.NewRequest(http.MethodPost, "/api/taker-controller/bisq/payment-accounts",
		strings.NewReader(`{"payment_method_id":"REVOLUT","fields":{"bad":"value"}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	proxy.ForwardJSON(rec, req, "/api/bisq/payment-accounts")

	if gotSecret != "monitor-secret" {
		t.Fatalf("internal secret = %q", gotSecret)
	}
	if !strings.Contains(gotBody, `"payment_method_id":"REVOLUT"`) {
		t.Fatalf("request body was not forwarded: %s", gotBody)
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown payment account field") {
		t.Fatalf("validation response = %d %s", rec.Code, rec.Body.String())
	}
}

// An upstream 401 is a service-credential failure, not an expired browser
// session: it must not reach the SPA as 401, or the dashboard drops to login.
func TestForwardJSONMapsUpstreamUnauthorizedToBadGateway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
	}))
	t.Cleanup(srv.Close)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/execution-quotes", strings.NewReader(`{}`))
	New(srv.URL).ForwardJSON(rec, req, "/internal/execution-quotes")

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if !strings.Contains(rec.Body.String(), "internal credentials") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestForwardJSONForwardsBisqFormPath(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, `{"supported":true}`)
	}))
	t.Cleanup(srv.Close)

	proxy := New(srv.URL)
	req := httptest.NewRequest(http.MethodGet, "/api/taker-controller/bisq/payment-methods/REVOLUT/form", nil)
	rec := httptest.NewRecorder()
	proxy.ForwardJSON(rec, req, "/api/bisq/payment-methods/REVOLUT/form")
	if gotPath != "/api/bisq/payment-methods/REVOLUT/form" || rec.Code != http.StatusOK {
		t.Fatalf("path/status = %q %d", gotPath, rec.Code)
	}
}

func TestForwardJSONForwardsIdempotencyKeyAndTimeoutOverride(t *testing.T) {
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		time.Sleep(120 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)

	proxy := New(srv.URL)
	proxy.Client = &http.Client{Timeout: 40 * time.Millisecond}

	req := httptest.NewRequest(http.MethodPost, "/api/taker-controller/cex/tradeflow", strings.NewReader(`{}`))
	req.Header.Set("Idempotency-Key", "idem-abc-123")
	rec := httptest.NewRecorder()
	proxy.ForwardJSONWithTimeout(rec, req, "/api/cex/tradeflow", 2*time.Second)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if gotKey != "idem-abc-123" {
		t.Fatalf("Idempotency-Key = %q, want idem-abc-123", gotKey)
	}
}

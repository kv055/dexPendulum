package takerproxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestForwardJSONWithHeadersSetsServerSideOperator(t *testing.T) {
	var got []string
	var gotSecret string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Values("X-Dashboard-Operator")
		gotSecret = r.Header.Get("X-Internal-Secret")
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	proxy := New(srv.URL).WithInternalSecret("s3cret")
	req := httptest.NewRequest(http.MethodPost, "/api/taker-controller/transactions/7/confirm-fiat-received", strings.NewReader(`{}`))
	// A browser-supplied value must never reach the taker.
	req.Header.Set("X-Dashboard-Operator", "spoofed")
	rec := httptest.NewRecorder()
	proxy.ForwardJSONWithHeaders(rec, req, "/api/transactions/7/confirm-fiat-received",
		http.Header{"X-Dashboard-Operator": []string{"kili"}})

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if len(got) != 1 || got[0] != "kili" {
		t.Fatalf("operator header = %v, want [kili]", got)
	}
	if gotSecret != "s3cret" {
		t.Fatalf("internal secret = %q", gotSecret)
	}
}

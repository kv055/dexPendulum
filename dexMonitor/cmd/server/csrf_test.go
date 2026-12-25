package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSameOriginMutationGuard(t *testing.T) {
	okHandler := sameOriginMutationGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	cases := []struct {
		name         string
		method       string
		host         string
		origin       string
		secFetchSite string
		wantStatus   int
	}{
		{
			name:       "GET ignores cross-origin headers",
			method:     http.MethodGet,
			host:       "dex.example.com",
			origin:     "https://evil.example.com",
			wantStatus: http.StatusNoContent,
		},
		{
			name:         "same-origin POST allowed",
			method:       http.MethodPost,
			host:         "dex.example.com",
			origin:       "https://dex.example.com",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusNoContent,
		},
		{
			name:         "same-origin POST with explicit port allowed",
			method:       http.MethodPost,
			host:         "dex.example.com:5443",
			origin:       "https://dex.example.com:5443",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusNoContent,
		},
		{
			name:         "same-origin POST with default 443 port matches host without port",
			method:       http.MethodPost,
			host:         "dex.example.com",
			origin:       "https://dex.example.com:443",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusNoContent,
		},
		{
			name:       "non-browser POST without Origin or Sec-Fetch-Site allowed",
			method:     http.MethodPost,
			host:       "dex.example.com",
			wantStatus: http.StatusNoContent,
		},
		{
			name:         "cross-site Sec-Fetch-Site rejected",
			method:       http.MethodPost,
			host:         "dex.example.com",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "same-site subdomain Sec-Fetch-Site rejected",
			method:       http.MethodPost,
			host:         "dex.example.com",
			origin:       "https://other.example.com",
			secFetchSite: "same-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:       "mismatched Origin rejected",
			method:     http.MethodPut,
			host:       "dex.example.com",
			origin:     "https://evil.example.com",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "null Origin rejected",
			method:     http.MethodDelete,
			host:       "dex.example.com",
			origin:     "null",
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "https://"+tc.host+"/api/taker-controller/cex/tradeflow", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.secFetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
			}
			rec := httptest.NewRecorder()
			okHandler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

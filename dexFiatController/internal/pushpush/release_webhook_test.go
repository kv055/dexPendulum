package pushpush

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReleaseWebhookProblem(t *testing.T) {
	cases := []struct {
		name, url, token string
		wantMissing      []string
	}{
		{"configured", "http://taker-controller:5001/api/webhooks/dex-release", "secret", nil},
		{"token missing", "http://taker-controller:5001/api/webhooks/dex-release", " ", []string{"PUSHPUSH_DEX_RELEASE_TOKEN"}},
		{"url missing", "", "secret", []string{"PUSHPUSH_DEX_RELEASE_URL"}},
		{"both missing", "", "", []string{"PUSHPUSH_DEX_RELEASE_URL", "PUSHPUSH_DEX_RELEASE_TOKEN"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Config{ReleaseURL: tc.url, ReleaseToken: tc.token}.ReleaseWebhookProblem()
			if len(tc.wantMissing) == 0 {
				if got != "" {
					t.Fatalf("problem = %q, want none", got)
				}
				return
			}
			if !strings.HasPrefix(got, "release webhook not configured") {
				t.Fatalf("problem = %q, want release webhook not configured", got)
			}
			for _, name := range tc.wantMissing {
				if !strings.Contains(got, name) {
					t.Fatalf("problem = %q, want it to name %s", got, name)
				}
			}
		})
	}
}

func TestHealthReportsReleaseWebhook(t *testing.T) {
	cases := []struct {
		name           string
		cfg            Config
		wantStatus     string
		wantConfigured bool
	}{
		{"configured", Config{ReleaseURL: "http://taker", ReleaseToken: "secret"}, "ok", true},
		{"token missing", Config{ReleaseURL: "http://taker"}, "degraded", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: tc.cfg}
			rec := httptest.NewRecorder()
			s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
			// A missing release configuration must never fail the liveness probe.
			if rec.Code != http.StatusOK {
				t.Fatalf("status code = %d, want 200", rec.Code)
			}
			var body struct {
				Status string `json:"status"`
				Checks struct {
					ReleaseWebhook struct {
						Configured bool   `json:"configured"`
						Error      string `json:"error"`
					} `json:"release_webhook"`
				} `json:"checks"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Status != tc.wantStatus || body.Checks.ReleaseWebhook.Configured != tc.wantConfigured {
				t.Fatalf("body = %+v, want status %q configured %v", body, tc.wantStatus, tc.wantConfigured)
			}
			if !tc.wantConfigured && !strings.Contains(body.Checks.ReleaseWebhook.Error, "release webhook not configured") {
				t.Fatalf("error = %q, want release webhook not configured", body.Checks.ReleaseWebhook.Error)
			}
		})
	}
}

package pushpush

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Phones fill the JSON template with raw bank text, so real notifications are
// often not valid JSON. They must still reach handleNotify: without a secret it
// answers 401, while the generated JSON binding would answer 400 and lose them.
func TestNotifyAcceptsUnescapedPhoneBodies(t *testing.T) {
	mux := http.NewServeMux()
	(&Server{}).registerRoutes(mux)
	for name, body := range map[string]string{
		"valid JSON": `{"app":"Revolut","title":"Payment","text":"Alice sent you €200"}`,
		"line break": "{\"app\":\"Revolut\",\"title\":\"Payment\",\"text\":\"Alice sent you €200\nRef 42\"}",
		"quotes":     `{"app":"Revolut","title":"Payment","text":"Alice sent you €200 "ref 42""}`,
		"plain text": "Alice sent you €200",
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/notify", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, req)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d (%s), want 401 from handleNotify", recorder.Code, strings.TrimSpace(recorder.Body.String()))
			}
		})
	}
}

func TestParsePhoneTemplateRecoversUnescapedText(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want Notification
	}{
		"line break": {
			"{\"app\":\"Revolut\",\"title\":\"Payment\",\"text\":\"Alice sent you €200\nRef 42\"}",
			Notification{App: "Revolut", Title: "Payment", Text: "Alice sent you €200\nRef 42"},
		},
		"quotes at the end": {
			`{"app":"N26","title":"Bob "Bobby" Meier","text":"€200 received "ref 42""}`,
			Notification{App: "N26", Title: `Bob "Bobby" Meier`, Text: `€200 received "ref 42"`},
		},
		"with time": {
			"{\"app\":\"Revolut\",\"title\":\"You received €1\",\"text\":\"from \"Erika\"\",\"time\":\"1783110191\"}\n",
			Notification{App: "Revolut", Title: "You received €1", Text: `from "Erika"`, Time: "1783110191"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, valid := extractJSONObject([]byte(tc.body)); valid {
				t.Fatal("fixture is valid JSON and doesn't exercise the fallback")
			}
			got, ok := parsePhoneTemplate([]byte(tc.body))
			if !ok || got != tc.want {
				t.Fatalf("got %+v (%v), want %+v", got, ok, tc.want)
			}
		})
	}
	if _, ok := parsePhoneTemplate([]byte("Alice sent you €200")); ok {
		t.Fatal("plain text matched the JSON template")
	}
}

func TestRegisterRoutes(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		mux := http.NewServeMux()
		(&Server{}).registerRoutes(mux)
		assertRoutePattern(t, mux, http.MethodPost, "/notify", "POST /notify")
		assertRoutePattern(t, mux, http.MethodPost, "/telegram-webhook", "POST /telegram-webhook")
		assertRoutePattern(t, mux, http.MethodGet, "/health", "GET /health")
		assertRoutePattern(t, mux, http.MethodPost, "/phone-heartbeat", "POST /phone-heartbeat")
		assertRoutePattern(t, mux, http.MethodGet, "/phone-heartbeat", "GET /phone-heartbeat")
		assertRoutePattern(t, mux, http.MethodGet, "/phone-callback-history", "GET /phone-callback-history")
		assertRoutePattern(t, mux, http.MethodGet, "/notification-health", "GET /notification-health")

		req := httptest.NewRequest(http.MethodPost, "/telegram-webhook", nil)
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("contentless webhook status = %d, want %d (body=%s)", recorder.Code, http.StatusUnauthorized, recorder.Body.String())
		}
		if recorder.Body.Len() != 0 {
			t.Fatalf("contentless webhook body = %q, want empty", recorder.Body.String())
		}
	})

	t.Run("capture", func(t *testing.T) {
		mux := http.NewServeMux()
		(&Server{captureOnly: true}).registerRoutes(mux)
		assertRoutePattern(t, mux, http.MethodGet, "/health", "GET /health")
		assertRoutePattern(t, mux, http.MethodPost, "/unknown/path", "/{path...}")
	})
}

func assertRoutePattern(t *testing.T, mux *http.ServeMux, method, path, want string) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	_, got := mux.Handler(req)
	if got != want {
		t.Fatalf("%s %s matched pattern %q, want %q", method, path, got, want)
	}
}

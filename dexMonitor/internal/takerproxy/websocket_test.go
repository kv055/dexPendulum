package takerproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestForwardWebSocketRelaysSameOriginOnly(t *testing.T) {
	var got http.Header
	var query string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, query = r.Header.Clone(), r.URL.RawQuery
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		kind, message, err := conn.Read(r.Context())
		if err == nil {
			_ = conn.Write(r.Context(), kind, append([]byte("echo "), message...))
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	t.Cleanup(upstream.Close)
	proxy := New(upstream.URL).WithInternalSecret("s3cret")
	dashboard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.ForwardWebSocket(w, r, "/ws/cex/hedge-stream")
	}))
	t.Cleanup(dashboard.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	header := http.Header{"Origin": {dashboard.URL}, "X-Internal-Secret": {"spoofed"}, "Cookie": {"session=1"}}
	conn, _, err := websocket.Dial(ctx, dashboard.URL+"/live?venue=kraken", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, message, err := conn.Read(ctx); err != nil || string(message) != "echo hello" {
		t.Fatalf("message = %q, %v", message, err)
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("upstream close was not relayed: %v", err)
	}
	if secret := got.Values("X-Internal-Secret"); len(secret) != 1 || secret[0] != "s3cret" || got.Get("Cookie") != "" || query != "venue=kraken" {
		t.Fatalf("upstream got headers %v, query %q", got, query)
	}

	got = nil
	header.Set("Origin", "https://attacker.example")
	if _, resp, err := websocket.Dial(ctx, dashboard.URL, &websocket.DialOptions{HTTPHeader: header}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden || got != nil {
		t.Fatalf("foreign origin: err=%v resp=%v upstream=%v", err, resp, got)
	}
	upstream.Close()
	header.Set("Origin", dashboard.URL)
	if _, resp, err := websocket.Dial(ctx, dashboard.URL, &websocket.DialOptions{HTTPHeader: header}); err == nil || resp == nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("taker down: err=%v resp=%v", err, resp)
	}
}

func TestForwardJSONPassesOnlyChosenHeaders(t *testing.T) {
	var got http.Header
	var length int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, length = r.Header.Clone(), r.ContentLength
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(upstream.Close)
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":1}`))
	for _, key := range []string{"Cookie", "Authorization", "X-Forwarded-For", "X-Internal-Secret", "Origin"} {
		req.Header.Set(key, "browser")
	}
	rec := httptest.NewRecorder()
	New(upstream.URL).WithInternalSecret("s3cret").ForwardJSON(rec, req, "/api/x")
	for _, key := range []string{"Cookie", "Authorization", "X-Forwarded-For", "Origin"} {
		if got.Get(key) != "" {
			t.Errorf("%s reached the taker: %q", key, got.Get(key))
		}
	}
	// Following it would hand the secret to wherever the redirect points.
	if rec.Code != http.StatusTemporaryRedirect || got.Get("X-Internal-Secret") != "s3cret" || length != 7 {
		t.Fatalf("status=%d secret=%q length=%d", rec.Code, got.Get("X-Internal-Secret"), length)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/x?a=%zz", nil)
	New(upstream.URL).ForwardJSON(rec, req, "/api/x")
	if body, _ := io.ReadAll(rec.Body); rec.Code != http.StatusBadRequest || !strings.Contains(string(body), "invalid_request") {
		t.Fatalf("bad query: %d %s", rec.Code, body)
	}
}

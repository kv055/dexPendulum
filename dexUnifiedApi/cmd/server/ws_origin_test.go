package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestSameOriginWS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	serverHost := strings.TrimPrefix(srv.URL, "http://")

	tests := []struct {
		name   string
		origin string
		wantOK bool
	}{
		{"no origin (non-browser client) allowed", "", true},
		{"matching origin with host and port allowed", "http://" + serverHost, true},
		{"cross origin rejected", "https://evil.example.com", false},
		{"unparseable origin rejected", "://not a url", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var opts *websocket.DialOptions
			if tc.origin != "" {
				opts = &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {tc.origin}}}
			}
			conn, resp, err := websocket.Dial(context.Background(), wsURL, opts)
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			if conn != nil {
				conn.CloseNow()
			}
			gotOK := err == nil
			if gotOK != tc.wantOK {
				t.Fatalf("websocket.Accept(origin=%q) ok=%v (err=%v), want %v", tc.origin, gotOK, err, tc.wantOK)
			}
		})
	}
}

// Package telegramtest provides an in-process fake of the Telegram Bot API for
// tests of webhook and getUpdates consumers.
package telegramtest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Call is one recorded Bot API request.
type Call struct {
	Method string
	Body   map[string]any
}

// FakeBot serves the Bot API methods the services use. getUpdates honours
// offset semantics (confirming updates below it) and returns 409 while a
// webhook is registered, like Telegram.
type FakeBot struct {
	Server *httptest.Server

	mu         sync.Mutex
	calls      []Call
	pending    []json.RawMessage
	webhookURL string
}

// New starts a fake bot; Close it when done.
func New() *FakeBot {
	f := &FakeBot{}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the server.
func (f *FakeBot) Close() { f.Server.Close() }

// HTTPClient returns a client that sends api.telegram.org requests to the fake.
func (f *FakeBot) HTTPClient() *http.Client {
	target, _ := url.Parse(f.Server.URL)
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.URL.Scheme = target.Scheme
			r.URL.Host = target.Host
			r.Host = target.Host
			return http.DefaultTransport.RoundTrip(r)
		}),
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Push queues raw update JSON objects (each must carry update_id).
func (f *FakeBot) Push(updates ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range updates {
		f.pending = append(f.pending, json.RawMessage(u))
	}
}

// SetWebhookURL simulates a registered webhook.
func (f *FakeBot) SetWebhookURL(u string) {
	f.mu.Lock()
	f.webhookURL = u
	f.mu.Unlock()
}

// WebhookURL returns the currently registered webhook URL.
func (f *FakeBot) WebhookURL() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.webhookURL
}

// Calls returns the recorded requests for method ("" = all).
func (f *FakeBot) Calls(method string) []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Call
	for _, c := range f.calls {
		if method == "" || c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// Pending returns how many updates Telegram would still deliver.
func (f *FakeBot) Pending() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pending)
}

func (f *FakeBot) serve(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	raw, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.calls = append(f.calls, Call{Method: method, Body: body})
	f.mu.Unlock()

	switch method {
	case "getUpdates":
		f.getUpdates(w, body)
	case "deleteWebhook":
		f.SetWebhookURL("")
		writeOK(w, true)
	case "setWebhook":
		u, _ := body["url"].(string)
		f.SetWebhookURL(u)
		writeOK(w, true)
	case "sendMessage":
		writeOK(w, map[string]any{"message_id": 1, "chat": map[string]any{"id": 1}})
	default:
		writeOK(w, true)
	}
}

func (f *FakeBot) getUpdates(w http.ResponseWriter, body map[string]any) {
	if f.WebhookURL() != "" {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":409,"description":"Conflict: can't use getUpdates method while webhook is active"}`))
		return
	}
	offset := int64(0)
	if v, ok := body["offset"].(float64); ok {
		offset = int64(v)
	}
	f.mu.Lock()
	var out []json.RawMessage
	if offset < 0 {
		if n := len(f.pending); n > 0 {
			out = f.pending[n-1:]
		}
	} else {
		kept := f.pending[:0]
		for _, u := range f.pending {
			if updateID(u) >= offset {
				kept = append(kept, u)
			}
		}
		f.pending = kept
		out = append(out, kept...)
	}
	f.mu.Unlock()
	if len(out) == 0 {
		time.Sleep(10 * time.Millisecond) // stand-in for the long poll
	}
	writeOK(w, out)
}

func updateID(raw json.RawMessage) int64 {
	var u struct {
		UpdateID int64 `json:"update_id"`
	}
	_ = json.Unmarshal(raw, &u)
	return u.UpdateID
}

func writeOK(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

package opsmcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestReadOnlyTransportRejectsWrites(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	c, err := NewClient(srv.URL, "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		req, _ := http.NewRequest(m, srv.URL+"/api/transactions/1/confirm-fiat-received", strings.NewReader("{}"))
		if _, err := c.http.Do(req); !errors.Is(err, errMethodNotAllowed) {
			t.Fatalf("%s: want errMethodNotAllowed, got %v", m, err)
		}
	}
	if called {
		t.Fatal("a write request reached the API")
	}
}

func TestRedact(t *testing.T) {
	in := `{
	  "id": 7,
	  "status_reason": "seller did not pay",
	  "counterparty_payment_info": {"holder_name": "Maximilian Mustermann", "iban": "DE89370400440532013000", "method": "SEPA", "amount": 120.5},
	  "dex_fiat_arrival": {"sender_name": "Maximilian Mustermann", "amount": 120.5, "reference": "abc"},
	  "robosats": {"robot_token": "supersecret", "nick": "BraveOtter"},
	  "nested": [{"password": "hunter2"}, {"api_key": ""}],
	  "embedded": {"payment_info": "{\"account_number\":\"1234567890\"}"}
	}`
	var got map[string]any
	if err := json.Unmarshal(Redact([]byte(in)), &got); err != nil {
		t.Fatal(err)
	}
	cpi := got["counterparty_payment_info"].(map[string]any)
	if cpi["holder_name"] != "Ma***nn" || cpi["iban"] != "DE***00" || cpi["method"] != "***" || cpi["amount"] != 120.5 {
		t.Fatalf("payment info not masked: %v", cpi)
	}
	arr := got["dex_fiat_arrival"].(map[string]any)
	if arr["sender_name"] != "Ma***nn" || arr["reference"] != "abc" || arr["amount"] != 120.5 {
		t.Fatalf("fiat arrival wrong: %v", arr)
	}
	if got["robosats"].(map[string]any)["robot_token"] != redactedSecret {
		t.Fatal("robot token leaked")
	}
	if got["nested"].([]any)[0].(map[string]any)["password"] != redactedSecret {
		t.Fatal("password leaked")
	}
	if got["nested"].([]any)[1].(map[string]any)["api_key"] != "" {
		t.Fatal("empty secret should stay empty so 'not configured' is visible")
	}
	if got["embedded"].(map[string]any)["payment_info"].(map[string]any)["account_number"] != "12***90" {
		t.Fatalf("embedded payment info not masked: %v", got["embedded"])
	}
	if got["status_reason"] != "seller did not pay" {
		t.Fatal("non-sensitive field changed")
	}
	if string(Redact([]byte("plain error"))) != "plain error" {
		t.Fatal("plain-text body should pass through")
	}
}

// fakeAPI records every request and serves canned JSON per path.
type fakeAPI struct {
	mu       sync.Mutex
	requests []*http.Request
	routes   map[string]string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Clone(context.Background()))
	f.mu.Unlock()
	if r.Header.Get(internalSecretHeader) != "test-secret" {
		http.Error(w, `{"error":"missing or invalid internal secret"}`, http.StatusUnauthorized)
		return
	}
	body, ok := f.routes[r.URL.Path]
	if !ok {
		body = `{"ok":true}`
	}
	if r.URL.Path == "/readyz" {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_, _ = w.Write([]byte(body))
}

var testNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func connect(t *testing.T, api *fakeAPI) *mcp.ClientSession {
	t.Helper()
	ts := httptest.NewServer(api)
	t.Cleanup(ts.Close)
	c, err := NewClient(ts.URL, "test-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(Config{Client: c, Now: func() time.Time { return testNow }})
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestEveryToolIsReadOnlyAndOnlyIssuesGETs(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{"/api/transactions": `{"transactions":[],"total":0}`}}
	cs := connect(t, api)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) < 15 {
		t.Fatalf("expected the full tool set, got %d", len(tools.Tools))
	}
	sample := map[string]any{"id": 1, "provider": "Kraken", "withdrawal_id": "w1"}
	for _, tool := range tools.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %s is not annotated read-only", tool.Name)
		}
		// Send only the arguments the tool declares; the SDK rejects extras.
		args := map[string]any{}
		schema, _ := json.Marshal(tool.InputSchema)
		var s struct {
			Properties map[string]any `json:"properties"`
		}
		_ = json.Unmarshal(schema, &s)
		for k := range s.Properties {
			if v, ok := sample[k]; ok {
				args[k] = v
			}
		}
		if res := call(t, cs, tool.Name, args); res.IsError {
			t.Errorf("tool %s failed: %s", tool.Name, text(res))
		}
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.requests) == 0 {
		t.Fatal("no API requests recorded")
	}
	for _, r := range api.requests {
		if r.Method != http.MethodGet {
			t.Errorf("non-GET request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get(operatorHeader) != OperatorName {
			t.Errorf("missing operator header on %s", r.URL.Path)
		}
	}
}

func TestGetTransactionMasksPaymentInfo(t *testing.T) {
	api := &fakeAPI{routes: map[string]string{
		"/api/transactions/42": `{"id":42,"status":"DexPositionTaken","counterparty_payment_info":{"iban":"DE89370400440532013000"}}`,
	}}
	cs := connect(t, api)
	out := text(call(t, cs, "get_transaction", map[string]any{"id": 42}))
	if strings.Contains(out, "DE89370400440532013000") || !strings.Contains(out, "DE***00") {
		t.Fatalf("IBAN not masked: %s", out)
	}
	if res := call(t, cs, "get_transaction", map[string]any{"id": 0}); !res.IsError {
		t.Fatal("id 0 should be rejected")
	}
}

func TestNonOKIsToolErrorWithBody(t *testing.T) {
	cs := connect(t, &fakeAPI{routes: map[string]string{"/api/lnd/wallet": `{"error":"lnd unreachable"}`}})
	// /readyz answers 503 in the fake, but the combined tool reports it as data.
	out := text(call(t, cs, "get_service_health", nil))
	if !strings.Contains(out, `"http_status": 503`) {
		t.Fatalf("readiness status missing: %s", out)
	}
}

func TestListAttentionTransactions(t *testing.T) {
	tx := func(id int, status, refill string, updated time.Time) map[string]any {
		return map[string]any{"id": id, "status": status, "btc_pool_refill_status": refill,
			"created_at": testNow.Add(-48 * time.Hour), "updated_at": updated,
			"counterparty_payment_info": map[string]any{"iban": "DE89370400440532013000"}}
	}
	list := map[string]any{"total": 5, "transactions": []any{
		tx(1, "DexPositionTaken", "", testNow.Add(-1*time.Hour)),                // fresh: not listed
		tx(2, "DexPositionTaken", "", testNow.Add(-10*time.Hour)),               // stale
		tx(3, "HedgeFailedNeedsReview", "", testNow.Add(-2*time.Hour)),          // review
		tx(4, "DexPositionReleased", "needs_review", testNow.Add(-1*time.Hour)), // refill review
		tx(5, "HedgelessPreparationFailed", "", testNow.Add(-30*time.Hour)),     // failed, older
	}}
	b, _ := json.Marshal(list)
	cs := connect(t, &fakeAPI{routes: map[string]string{"/api/transactions": string(b)}})

	res := call(t, cs, "list_attention_transactions", nil)
	if res.IsError {
		t.Fatal(text(res))
	}
	var got struct {
		Count int `json:"attention_count"`
		Items []struct {
			ID      int      `json:"id"`
			Reasons []string `json:"attention_reasons"`
			Idle    float64  `json:"idle_hours"`
		} `json:"attention_transactions"`
	}
	raw := text(res)
	if strings.Contains(raw, "DE89370400440532013000") {
		t.Fatal("payment info leaked through attention list")
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, it := range got.Items {
		ids = append(ids, it.ID)
	}
	want := []int{5, 3, 4, 2}
	if len(ids) != len(want) {
		t.Fatalf("ids %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids %v, want %v", ids, want)
		}
	}
	if got.Items[0].Idle != 30 || len(got.Items[0].Reasons) != 2 {
		t.Fatalf("item 5: %+v", got.Items[0])
	}
}

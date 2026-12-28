package bitcoin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchTransactionMempool(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tx/abc123", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"txid":"abc123","status":{"confirmed":false,"block_height":0}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ndf := &NetworkDataFetcher{
		client:    srv.Client(),
		userAgent: "test",
		baseURL:   srv.URL,
	}
	status, err := ndf.FetchTransaction(context.Background(), "abc123")
	if err != nil {
		t.Fatalf("FetchTransaction: %v", err)
	}
	if status.StatusLabel != "mempool" || status.Confirmed {
		t.Fatalf("status: %+v", status)
	}
}

func TestFetchTransactionConfirmed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tx/confirmed1", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"txid":"confirmed1","vin":[{"txid":"deposit"}],"status":{"confirmed":true,"block_height":100}}`))
	})
	mux.HandleFunc("/api/blocks/tip/height", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`102`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ndf := &NetworkDataFetcher{
		client:    srv.Client(),
		userAgent: "test",
		baseURL:   srv.URL,
	}
	status, err := ndf.FetchTransaction(context.Background(), "confirmed1")
	if err != nil {
		t.Fatalf("FetchTransaction: %v", err)
	}
	if status.StatusLabel != "confirmed" || status.Confirmations != 3 || len(status.InputTxIDs) != 1 || status.InputTxIDs[0] != "deposit" {
		t.Fatalf("status: %+v", status)
	}
}

func TestFetchTransactionNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	ndf := &NetworkDataFetcher{
		client:    srv.Client(),
		userAgent: "test",
		baseURL:   srv.URL,
	}
	status, err := ndf.FetchTransaction(context.Background(), "missing")
	if err != nil {
		t.Fatalf("FetchTransaction: %v", err)
	}
	if status.StatusLabel != "not_found" {
		t.Fatalf("status: %+v", status)
	}
}

func TestFetchTransactionFailsWhenTipHeightUnavailable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tx/confirmed1", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"txid":"confirmed1","vin":[{"txid":"deposit"}],"status":{"confirmed":true,"block_height":100}}`))
	})
	mux.HandleFunc("/api/blocks/tip/height", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusBadGateway)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ndf := &NetworkDataFetcher{
		client:    srv.Client(),
		userAgent: "test",
		baseURL:   srv.URL,
	}
	status, err := ndf.FetchTransaction(context.Background(), "confirmed1")
	if err == nil {
		t.Fatalf("expected error when tip height fetch fails, got status=%+v", status)
	}
}

func TestFetchTransactionRejectsUnboundResponse(t *testing.T) {
	for _, payload := range []string{`{"txid":"wrong"}`, `{"status":{"confirmed":false}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(payload)) }))
		ndf := &NetworkDataFetcher{client: srv.Client(), userAgent: "test", baseURL: srv.URL}
		_, err := ndf.FetchTransaction(t.Context(), "expected")
		srv.Close()
		if err == nil {
			t.Fatalf("accepted %s", payload)
		}
	}
}

func TestTransactionConfirmationsRequireMinedHeight(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		want        int
	}{
		{"absent", "", 0},
		{"null", `,"block_height":null`, 0},
		{"zero", `,"block_height":0`, 0},
		{"negative", `,"block_height":-1`, 0},
		{"future", `,"block_height":900001`, 0},
		{"tip", `,"block_height":900000`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/blocks/tip/height" {
					_, _ = w.Write([]byte("900000"))
					return
				}
				_, _ = w.Write([]byte(`{"txid":"abc","status":{"confirmed":true` + tc.field + `}}`))
			}))
			defer srv.Close()
			ndf := NetworkDataFetcher{client: srv.Client(), baseURL: srv.URL}
			got, err := ndf.TransactionConfirmations(t.Context(), "abc")
			if got != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("confirmations=%d err=%v", got, err)
			}
		})
	}
}

package lnd

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFindOnChainSendMatchesExactOutput(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/transactions" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"transactions": []map[string]any{
				{
					"tx_hash": "other", "amount": "-500",
					"dest_addresses": []string{"bc1qother"},
					"output_details": []map[string]any{{"address": "bc1qother", "amount": "500"}},
				},
				{
					"tx_hash": "deadbeef", "amount": "-1000000",
					"dest_addresses": []string{"bc1qdeposit"},
					"output_details": []map[string]any{{"address": "bc1qdeposit", "amount": "1000000"}},
				},
			},
		})
	}))
	defer server.Close()
	client := &Client{host: server.URL, httpClient: server.Client()}

	txid, found, err := client.FindOnChainSend(context.Background(), "bc1qdeposit", 1000000)
	if err != nil || !found || txid != "deadbeef" {
		t.Fatalf("FindOnChainSend = (%q, %v, %v), want (deadbeef, true, nil)", txid, found, err)
	}
	if _, found, err := client.FindOnChainSend(context.Background(), "bc1qdeposit", 999999); err != nil || found {
		t.Fatalf("wrong amount matched: found=%v err=%v", found, err)
	}
	if _, found, err := client.FindOnChainSend(context.Background(), "bc1qmissing", 1000000); err != nil || found {
		t.Fatalf("missing address matched: found=%v err=%v", found, err)
	}
	if _, _, err := client.FindOnChainSend(context.Background(), "", 1000000); err == nil {
		t.Fatal("empty address should fail validation")
	}
}

func TestLookupLightningPaymentNormalizesHashEncoding(t *testing.T) {
	hexAB := strings.Repeat("ab", 32)
	hexCD := strings.Repeat("cd", 32)
	rawAB, _ := hex.DecodeString(hexAB)
	rawCD, _ := hex.DecodeString(hexCD)
	b64URLAB := base64.URLEncoding.EncodeToString(rawAB)
	b64URLCD := base64.URLEncoding.EncodeToString(rawCD)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/v2/router/track/") {
			t.Errorf("unexpected endpoint %s %s (expected /v2/router/track/)", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/v2/router/track/")
		switch key {
		case b64URLAB:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{"payment_hash": hexAB, "status": "SUCCEEDED"},
			})
		case b64URLCD:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{"payment_hash": hexCD, "status": "FAILED"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 5, "message": "payment not found"})
		}
	}))
	defer server.Close()
	client := &Client{host: server.URL, httpClient: server.Client()}

	// Hex lookup
	status, found, err := client.LookupLightningPayment(context.Background(), hexAB)
	if err != nil || !found || status != "SUCCEEDED" {
		t.Fatalf("hex lookup = (%q, %v, %v), want (SUCCEEDED, true, nil)", status, found, err)
	}
	// Standard base64 input lookup
	status, found, err = client.LookupLightningPayment(context.Background(), base64.StdEncoding.EncodeToString(rawCD))
	if err != nil || !found || status != "FAILED" {
		t.Fatalf("base64 lookup = (%q, %v, %v), want (FAILED, true, nil)", status, found, err)
	}
	// Missing payment -> NOT_FOUND mapped to found=false, err=nil
	if _, found, err := client.LookupLightningPayment(context.Background(), strings.Repeat("ef", 32)); err != nil || found {
		t.Fatalf("missing hash matched: found=%v err=%v", found, err)
	}
	if _, _, err := client.LookupLightningPayment(context.Background(), "not-a-hash"); err == nil {
		t.Fatal("invalid hash should fail validation")
	}
}

func TestRelayNeedsUniqueLabeledExternalOutput(t *testing.T) {
	const label = "dexrelay-test"
	for _, tc := range []struct {
		name, net, output, ref string
		ours, duplicate, want  bool
	}{
		{"correct", "-10500", "10000", label, false, false, true},
		{"wallet debit includes other outputs and fees", "-10000", "3000", label, false, false, false},
		{"no output details", "-10000", "", label, false, false, false},
		{"incoming", "10000", "10000", label, false, false, false},
		{"change", "-11000", "10000", label, true, false, false},
		{"unrelated previous payment", "-10500", "10000", "other", false, false, false},
		{"duplicate", "-10500", "10000", label, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					var req SendOnChainRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Label != label {
						t.Errorf("missing label: %+v %v", req, err)
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"txid": "new"})
					return
				}
				tx := map[string]any{"tx_hash": "new", "amount": tc.net, "label": tc.ref, "dest_addresses": []string{"bc1qdeposit", "bc1qother"}}
				if tc.output != "" {
					tx["output_details"] = []map[string]any{{"output_index": "0", "address": "bc1qdeposit", "amount": tc.output, "is_our_address": tc.ours}, {"output_index": "1", "address": "bc1qother", "amount": "6500"}}
				}
				txs := []map[string]any{tx}
				if tc.duplicate {
					txs = append(txs, tx)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"transactions": txs})
			}))
			defer server.Close()
			client := &Client{host: server.URL, httpClient: server.Client()}
			ctx := context.Background()
			if tc.want {
				if _, err := client.SendOnChainWithLabel(ctx, "bc1qdeposit", 10000, 2, label); err != nil {
					t.Fatal(err)
				}
			}
			id, found, err := client.FindLabeledSend(ctx, "bc1qdeposit", 10000, label)
			if found != tc.want || (found && id != "new") || (err != nil) != tc.duplicate {
				t.Fatalf("id=%q found=%v err=%v", id, found, err)
			}
		})
	}
}

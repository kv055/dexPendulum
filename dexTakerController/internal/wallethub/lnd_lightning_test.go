package lnd

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func reverseBytes(in []byte) []byte {
	out := make([]byte, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}

func TestOpenChannelUsesNodePubkeyStringAndDecodesReversedTxidBytes(t *testing.T) {
	wantTxid := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	displayBytes, _ := hex.DecodeString(wantTxid)
	wireBase64 := base64.StdEncoding.EncodeToString(reverseBytes(displayBytes))

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/channels" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if _, hasLegacy := body["node_pubkey"]; hasLegacy {
			t.Fatalf("legacy base64 field node_pubkey must not be sent: %v", body)
		}
		if body["node_pubkey_string"] != "03abcd" {
			t.Fatalf("node_pubkey_string = %v, want 03abcd", body["node_pubkey_string"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"funding_txid_bytes": wireBase64,
			"output_index":       2,
		})
	}))
	defer srv.Close()

	c := &Client{host: srv.URL, httpClient: srv.Client()}
	resp, err := c.OpenChannel(context.Background(), "03abcd", 500000, 0, 5, 0, false)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	if resp.FundingTxid != wantTxid || resp.OutputIndex != 2 {
		t.Fatalf("resp = %+v, want txid=%s output=2", resp, wantTxid)
	}
}

func TestParseChannelPoint(t *testing.T) {
	txid, idx, err := parseChannelPoint("abcdef0123456789:3")
	if err != nil || txid != "abcdef0123456789" || idx != 3 {
		t.Fatalf("got (%q, %d, %v)", txid, idx, err)
	}
	for _, bad := range []string{"", "nocolon", "abc:-1", "abc:notanint", ":0", "a/b:0", "a:b:0"} {
		if _, _, err := parseChannelPoint(bad); err == nil {
			t.Fatalf("expected error for malformed channel point %q", bad)
		}
	}
}

func TestCloseChannelReadsStreamingNDJSONWithoutWaitingForEOF(t *testing.T) {
	wantTxid := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	displayBytes, _ := hex.DecodeString(wantTxid)
	wireBase64 := base64.StdEncoding.EncodeToString(reverseBytes(displayBytes))

	c := &Client{
		host: "https://lnd.test",
		httpClient: &http.Client{
			Transport: paymentRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodDelete || r.URL.Path != "/v1/channels/abc123/1" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
				}
				if r.URL.Query().Get("force") != "false" || r.URL.Query().Get("sat_per_vbyte") != "9" {
					t.Fatalf("unexpected query %s", r.URL.RawQuery)
				}
				pr, pw := io.Pipe()
				go func() {
					_, _ = io.WriteString(pw, `{"result":{"close_pending":{"txid":"`+wireBase64+`","output_index":0}}}`+"\n")
					// Keep stream open (no EOF) just like real LND waiting for block confirmation.
				}()
				return &http.Response{StatusCode: http.StatusOK, Body: pr, Header: make(http.Header)}, nil
			}),
		},
	}

	resp, err := c.CloseChannel(context.Background(), "abc123:1", false, 9)
	if err != nil {
		t.Fatalf("CloseChannel: %v", err)
	}
	if resp.ClosingTxid != wantTxid {
		t.Fatalf("ClosingTxid = %q, want %q", resp.ClosingTxid, wantTxid)
	}
}

func TestPayInvoiceRejectsNegativeFeeLimit(t *testing.T) {
	c := &Client{host: "https://lnd.test", httpClient: &http.Client{}}
	if _, err := c.PayInvoice(context.Background(), "lnbc1test", -1); err == nil {
		t.Fatal("expected error for negative feeLimitSat")
	}
}

func TestHoldPaymentIncludesCLTVLimit(t *testing.T) {
	hash := strings.Repeat("b", 64)
	var gotCLTV float64
	calls := 0
	c := &Client{
		host: "https://lnd.test",
		httpClient: &http.Client{
			Transport: paymentRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return paymentResponse(http.StatusNotFound, `{"code":5,"message":"payment not found"}`), nil
				}
				var req map[string]any
				_ = json.NewDecoder(r.Body).Decode(&req)
				gotCLTV, _ = req["cltv_limit"].(float64)
				return paymentResponse(http.StatusOK, `{"result":{"payment_hash":"`+hash+`","status":"IN_FLIGHT"}}`+"\n"), nil
			}),
		},
	}
	status, err := c.HoldPayment(context.Background(), "lnbc1hold", hash, 10)
	if err != nil || status != "IN_FLIGHT" {
		t.Fatalf("status=%q err=%v", status, err)
	}
	if int(gotCLTV) != 2016 {
		t.Fatalf("cltv_limit = %v, want 2016", gotCLTV)
	}
}

func TestHandleWalletStatePersistsSeedBeforeInitWallet(t *testing.T) {
	words := make([]string, 24)
	for i := range words {
		words[i] = "word"
	}

	t.Run("aborts initwallet if seed persistence fails", func(t *testing.T) {
		initCalled := false
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/state":
				_ = json.NewEncoder(w).Encode(stateResponse{State: "NON_EXISTING"})
			case "/v1/genseed":
				_ = json.NewEncoder(w).Encode(genSeedResponse{CipherSeedMnemonic: words})
			case "/v1/initwallet":
				initCalled = true
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := &Client{host: srv.URL, httpClient: srv.Client()}
		err := c.handleWalletState(context.Background(), "", "secret-pass", InitConfig{
			PersistGeneratedSeed: func(context.Context, string) error {
				return errors.New("postgres unavailable")
			},
		})
		if err == nil {
			t.Fatal("expected error when PersistGeneratedSeed fails")
		}
		if initCalled {
			t.Fatal("/v1/initwallet was called despite seed persistence failure")
		}
	})

	t.Run("persists seed strictly before initwallet", func(t *testing.T) {
		var order []string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/state":
				_ = json.NewEncoder(w).Encode(stateResponse{State: "NON_EXISTING"})
			case "/v1/genseed":
				_ = json.NewEncoder(w).Encode(genSeedResponse{CipherSeedMnemonic: words})
			case "/v1/initwallet":
				order = append(order, "initwallet")
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := &Client{host: srv.URL, httpClient: srv.Client()}
		err := c.handleWalletState(context.Background(), "", "secret-pass", InitConfig{
			PersistGeneratedSeed: func(_ context.Context, mnemonic string) error {
				if len(strings.Fields(mnemonic)) != 24 {
					t.Fatalf("unexpected mnemonic word count: %d", len(strings.Fields(mnemonic)))
				}
				order = append(order, "persist_seed")
				return nil
			},
		})
		if err != nil {
			t.Fatalf("handleWalletState: %v", err)
		}
		if len(order) != 2 || order[0] != "persist_seed" || order[1] != "initwallet" {
			t.Fatalf("order = %v, want [persist_seed initwallet]", order)
		}
	})
}

func TestVerifyAndSubscribeChannelBackups(t *testing.T) {
	scbBytes := []byte("encrypted-scb-v1")
	scbB64 := base64.StdEncoding.EncodeToString(scbBytes)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/channels/backup/verify":
			var req ChanBackupSnapshot
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode verify request: %v", err)
			}
			if req.MultiChanBackup == nil || req.MultiChanBackup.MultiChanBackup != scbB64 {
				t.Fatalf("unexpected verify payload: %+v", req)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/v1/channels/backup/subscribe":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": ChanBackupSnapshot{
					MultiChanBackup: &MultiChanBackup{
						MultiChanBackup: scbB64,
						ChanPoints:      []ChannelPoint{{FundingTxidStr: "abc", OutputIndex: 0}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{host: srv.URL, httpClient: srv.Client()}
	if err := c.VerifyChannelBackups(context.Background(), scbBytes); err != nil {
		t.Fatalf("VerifyChannelBackups: %v", err)
	}

	var gotRaw []byte
	var gotCount int
	_ = c.SubscribeChannelBackups(context.Background(), func(raw []byte, count int) {
		gotRaw = raw
		gotCount = count
	})
	if string(gotRaw) != string(scbBytes) || gotCount != 1 {
		t.Fatalf("subscription emitted (%q, %d), want (%q, 1)", gotRaw, gotCount, scbBytes)
	}
	cachedRaw, cachedCount := c.LastExportedChannelBackup()
	if string(cachedRaw) != string(scbBytes) || cachedCount != 1 {
		t.Fatalf("cached backup = (%q, %d), want (%q, 1)", cachedRaw, cachedCount, scbBytes)
	}
}

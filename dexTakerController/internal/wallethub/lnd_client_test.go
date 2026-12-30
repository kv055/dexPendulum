package lnd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInitConfigHasRestoreSecret(t *testing.T) {
	empty := InitConfig{}
	if empty.HasRestoreSecret() {
		t.Fatal("empty InitConfig should not have restore secret")
	}
	cfg := InitConfig{CipherSeedMnemonic: make([]string, 24)}
	if !cfg.HasRestoreSecret() {
		t.Fatal("cipher seed mnemonic should count as restore secret")
	}
}

func TestWalletJustInitializedDefaultsFalse(t *testing.T) {
	client := &Client{}
	if client.WalletJustInitialized() {
		t.Fatal("WalletJustInitialized() = true, want false before init")
	}
}

func TestInitConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     InitConfig
		wantErr bool
	}{
		{
			name: "mnemonic only",
			cfg: InitConfig{
				CipherSeedMnemonic: []string{
					"alpha", "beta", "gamma", "delta", "epsilon", "zeta",
					"eta", "theta", "iota", "kappa", "lambda", "mu",
					"nu", "xi", "omicron", "pi", "rho", "sigma",
					"tau", "upsilon", "phi", "chi", "psi", "omega",
				},
			},
		},
		{
			name: "empty config for fresh wallet",
			cfg:  InitConfig{},
		},
		{
			name: "short mnemonic",
			cfg: InitConfig{
				CipherSeedMnemonic: []string{"alpha", "beta"},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatal("expected validation error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}

func TestMultiBackupBytes(t *testing.T) {
	raw := []byte("encrypted-scb-payload")
	snapshot := &ChanBackupSnapshot{
		MultiChanBackup: &MultiChanBackup{
			MultiChanBackup: base64.StdEncoding.EncodeToString(raw),
			ChanPoints: []ChannelPoint{
				{FundingTxidStr: "abc", OutputIndex: 1},
			},
		},
	}

	got, count, err := MultiBackupBytes(snapshot)
	if err != nil {
		t.Fatalf("MultiBackupBytes() error = %v", err)
	}
	if count != 1 {
		t.Fatalf("channel count = %d, want 1", count)
	}
	if string(got) != string(raw) {
		t.Fatalf("backup bytes = %q, want %q", got, raw)
	}
}

func TestMultiBackupBytesEmptySnapshot(t *testing.T) {
	got, count, err := MultiBackupBytes(nil)
	if err != nil {
		t.Fatalf("MultiBackupBytes(nil) error = %v", err)
	}
	if got != nil || count != 0 {
		t.Fatalf("got (%q, %d), want (nil, 0)", got, count)
	}
}

func TestSyncChannelBackupsRestoresOnlyAfterFreshInit(t *testing.T) {
	existing := []byte("stored-scb")
	exported := []byte("exported-scb")
	restoreCalled := false

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/channels/backup/restore":
			restoreCalled = true
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(restoreChanBackupResponse{NumRestored: 1})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/channels/backup":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(ChanBackupSnapshot{
				MultiChanBackup: &MultiChanBackup{
					MultiChanBackup: base64.StdEncoding.EncodeToString(exported),
					ChanPoints:      []ChannelPoint{{FundingTxidStr: "abc", OutputIndex: 0}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &Client{host: server.URL, httpClient: server.Client()}

	if err := client.syncChannelBackups(context.Background(), existing); err != nil {
		t.Fatalf("syncChannelBackups() error = %v", err)
	}
	if restoreCalled {
		t.Fatal("restore called on normal restart")
	}
	got, count := client.LastExportedChannelBackup()
	if count != 1 || string(got) != string(exported) {
		t.Fatalf("export = (%q, %d), want (%q, 1)", got, count, exported)
	}

	restoreCalled = false
	client.walletJustInitialized = true
	if err := client.syncChannelBackups(context.Background(), existing); err != nil {
		t.Fatalf("syncChannelBackups() after init error = %v", err)
	}
	if !restoreCalled {
		t.Fatal("restore not called after fresh wallet init")
	}
}

func TestLNDAPIErrorWalletLockedIsReadable(t *testing.T) {
	body := []byte(`{"code":2,"message":"wallet locked, unlock it to enable full RPC access","details":[]}`)
	err := newLNDAPIError(http.MethodGet, "/v1/balance/blockchain", 500, body)
	want := "the LND wallet is locked"
	if got := err.Error(); !strings.Contains(got, want) || strings.Contains(got, `"code":2`) {
		t.Fatalf("Error() = %q, want readable message containing %q without raw JSON", got, want)
	}
}

func TestLNDAPIErrorUnknownMessageFallsBackToLNDText(t *testing.T) {
	body := []byte(`{"code":1,"message":"something else failed"}`)
	err := newLNDAPIError("POST", "/v1/channels", 500, body).(*LNDAPIError)
	if err.Message != "something else failed" || err.Code != 1 {
		t.Fatalf("LNDAPIError = %+v", err)
	}
}

func TestLNDAPIErrorReadsBothRESTShapes(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		code   int
		detail string
	}{
		"unary call":             {`{"code":5,"message":"unable to locate invoice","details":[]}`, 5, "unable to locate invoice"},
		"streaming call":         {lndPaymentNotFound, 5, "payment isn't initiated"},
		"error string duplicate": {`{"error":"wallet locked","code":2,"message":"wallet locked"}`, 2, "wallet locked"},
		"not JSON":               {"bad gateway", 0, "bad gateway"},
	} {
		t.Run(name, func(t *testing.T) {
			err := newLNDAPIError(http.MethodGet, "/v2/router/track/x", 404, []byte(tc.body)).(*LNDAPIError)
			if err.Code != tc.code || err.Detail != tc.detail {
				t.Fatalf("code=%d detail=%q, want %d %q", err.Code, err.Detail, tc.code, tc.detail)
			}
		})
	}
}

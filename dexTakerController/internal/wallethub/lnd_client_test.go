package lnd

import (
	"context"
	"math"
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc"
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

func TestMultiBackup(t *testing.T) {
	raw := []byte("encrypted-scb-payload")
	multi := &lnrpc.MultiChanBackup{MultiChanBackup: raw, ChanPoints: []*lnrpc.ChannelPoint{{OutputIndex: 1}}}
	single := &lnrpc.ChannelBackups{ChanBackups: []*lnrpc.ChannelBackup{{}, {}}}
	for name, tc := range map[string]struct {
		snapshot *lnrpc.ChanBackupSnapshot
		want     string
		count    int
	}{
		"channel points":               {&lnrpc.ChanBackupSnapshot{MultiChanBackup: multi, SingleChanBackups: single}, string(raw), 1},
		"count from single backups":    {&lnrpc.ChanBackupSnapshot{MultiChanBackup: &lnrpc.MultiChanBackup{MultiChanBackup: raw}, SingleChanBackups: single}, string(raw), 2},
		"no blob ignores the singles":  {&lnrpc.ChanBackupSnapshot{MultiChanBackup: &lnrpc.MultiChanBackup{}, SingleChanBackups: single}, "", 0},
		"empty snapshot":               {&lnrpc.ChanBackupSnapshot{}, "", 0},
		"missing snapshot (nil value)": {nil, "", 0},
	} {
		if got, count := multiBackup(tc.snapshot); string(got) != tc.want || count != tc.count {
			t.Errorf("%s: multiBackup() = (%q, %d), want (%q, %d)", name, got, count, tc.want, tc.count)
		}
	}
}

func TestSyncChannelBackupsRestoresOnlyWhenNeeded(t *testing.T) {
	existing := []byte("stored-scb")
	exported := []byte("exported-scb")
	restored, live := 0, true
	client := fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
		switch method {
		case "GetState":
			return &lnrpc.GetStateResponse{State: lnrpc.WalletState_SERVER_ACTIVE}, nil
		case "RestoreChannelBackups":
			if got := req.(*lnrpc.RestoreChanBackupRequest).GetMultiChanBackup(); string(got) != string(existing) {
				t.Errorf("restored %q, want %q", got, existing)
			}
			restored, live = restored+1, true
			return &lnrpc.RestoreBackupResponse{NumRestored: 1}, nil
		case "ExportAllChannelBackups":
			multi := &lnrpc.MultiChanBackup{MultiChanBackup: exported}
			if live {
				multi.ChanPoints = []*lnrpc.ChannelPoint{{}}
			}
			return &lnrpc.ChanBackupSnapshot{MultiChanBackup: multi}, nil
		}
		return nil, unexpected(t, method)
	}}.client(t)

	if err := client.syncChannelBackups(t.Context(), existing, 1); err != nil {
		t.Fatalf("syncChannelBackups() error = %v", err)
	}
	if restored != 0 {
		t.Fatal("restore called on normal restart")
	}
	if got, count := client.LastExportedChannelBackup(); count != 1 || string(got) != string(exported) {
		t.Fatalf("export = (%q, %d), want (%q, 1)", got, count, exported)
	}

	// LND crashed after wallet creation but before the restore.
	live = false
	if err := client.syncChannelBackups(t.Context(), existing, 1); err != nil || restored != 1 {
		t.Fatalf("interrupted restore: restored=%d err=%v", restored, err)
	}

	client.walletJustInitialized = true
	if err := client.syncChannelBackups(t.Context(), existing, 0); err != nil {
		t.Fatalf("syncChannelBackups() after init error = %v", err)
	}
	if restored != 2 {
		t.Fatal("restore not called after fresh wallet init")
	}
}

func TestSpendableConfirmedSat(t *testing.T) {
	balance := &OnChainBalanceResponse{ConfirmedBalance: 100_000, LockedBalance: 20_000, ReservedBalanceAnchorChan: 10_000}
	if got := SpendableConfirmedSat(balance); got != 70_000 {
		t.Fatalf("spendable = %d, want 70000", got)
	}
	balance.LockedBalance = 95_000
	if got := SpendableConfirmedSat(balance); got != 0 {
		t.Fatalf("overcommitted spendable = %d, want 0", got)
	}
	if got := SpendableConfirmedSat(nil); got != 0 {
		t.Fatalf("missing balance = %d, want 0", got)
	}
}

func TestConfirmedBalanceForAddressSumsOnlyThatAddress(t *testing.T) {
	client := fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
		if r, ok := req.(*lnrpc.ListUnspentRequest); !ok || r.MinConfs != 1 || r.MaxConfs != math.MaxInt32 {
			t.Errorf("%s request = %v; must ask for confirmed outputs only", method, req)
		}
		return &lnrpc.ListUnspentResponse{Utxos: []*lnrpc.Utxo{
			{Address: "bc1qhub", AmountSat: 1000}, {Address: "bc1qother", AmountSat: 5}, {Address: "BC1QHUB", AmountSat: 20},
		}}, nil
	}}.client(t)
	if got, err := client.ConfirmedBalanceForAddress(t.Context(), " bc1qhub "); err != nil || got != 1020 {
		t.Fatalf("balance = %d, %v; want 1020", got, err)
	}
}

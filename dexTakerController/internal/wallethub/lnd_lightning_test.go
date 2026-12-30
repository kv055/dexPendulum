package lnd

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc"
	"google.golang.org/grpc"
)

const testTxid = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// wireTxid returns testTxid the way LND sends it: raw bytes in reverse order.
func wireTxid(t *testing.T) []byte {
	raw, err := hex.DecodeString(testTxid)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(raw)
	return raw
}

func TestOpenChannelRequestAndFundingTxid(t *testing.T) {
	c := fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
		r, ok := req.(*lnrpc.OpenChannelRequest)
		if !ok {
			return nil, unexpected(t, method)
		}
		if method != "OpenChannelSync" || r.NodePubkeyString != "03abcd" || r.LocalFundingAmount != 500_000 || r.PushSat != 7 ||
			r.SatPerVbyte != 5 || r.TargetConf != 6 || !r.Private || r.SpendUnconfirmed {
			t.Errorf("%s request = %v", method, r)
		}
		return &lnrpc.ChannelPoint{FundingTxid: &lnrpc.ChannelPoint_FundingTxidBytes{FundingTxidBytes: wireTxid(t)}, OutputIndex: 2}, nil
	}}.client(t)
	resp, err := c.OpenChannel(t.Context(), " 03abcd ", 500_000, 7, 5, 6, true)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	if resp.FundingTxid != testTxid || resp.OutputIndex != 2 {
		t.Fatalf("resp = %+v, want txid=%s output=2", resp, testTxid)
	}
}

// LND's fee fields are unsigned. A negative rate must not wrap around.
func TestInvalidFeeRatesNeverReachLND(t *testing.T) {
	c := fakeServer{}.client(t) // any call fails the test
	if _, err := c.OpenChannel(t.Context(), "03abcd", 500_000, 0, -1, 0, false); err == nil {
		t.Error("opened a channel with a negative fee rate")
	}
	if _, err := c.OpenChannel(t.Context(), "03abcd", 500_000, 0, 1, math.MaxInt32+1, false); err == nil {
		t.Error("opened a channel with an overflowing confirmation target")
	}
	if _, err := c.SendOnChainWithLabel(t.Context(), "bc1q", 1000, -1, "x"); err == nil {
		t.Error("sent coins with a negative fee rate")
	}
}

func TestCloseChannelReturnsAtBroadcastWithoutWaitingForConfirmation(t *testing.T) {
	c := fakeServer{stream: func(method string, stream grpc.ServerStream) error {
		var req lnrpc.CloseChannelRequest
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		txid, err := lnrpc.GetChanPointFundingTxid(req.ChannelPoint)
		if method != "CloseChannel" || err != nil || txid.String() != testTxid || req.ChannelPoint.OutputIndex != 1 || req.Force || req.SatPerVbyte != 9 {
			t.Errorf("%s request = %v (%v)", method, &req, err)
		}
		if err := stream.SendMsg(&lnrpc.CloseStatusUpdate{Update: &lnrpc.CloseStatusUpdate_ClosePending{ClosePending: &lnrpc.PendingUpdate{Txid: wireTxid(t)}}}); err != nil {
			return err
		}
		// Real LND keeps the stream open until the block confirmation.
		<-stream.Context().Done()
		return nil
	}}.client(t)
	resp, err := c.CloseChannel(t.Context(), testTxid+":1", false, 9)
	if err != nil || resp.ClosingTxid != testTxid {
		t.Fatalf("CloseChannel = %+v, %v; want %s", resp, err, testTxid)
	}
}

func TestCloseChannelRejectsMalformedChannelPoint(t *testing.T) {
	c := fakeServer{}.client(t) // any call fails the test
	for _, bad := range []string{"", "nocolon", testTxid + ":-1", testTxid + ":notanint", ":0", "a/b:0", "a:b:0", "abcdef:3"} {
		if _, err := c.CloseChannel(t.Context(), bad, false, 1); err == nil {
			t.Errorf("expected error for malformed channel point %q", bad)
		}
	}
}

func TestHandleWalletStatePersistsSeedBeforeInitWallet(t *testing.T) {
	words := slices.Repeat([]string{"word"}, 24)
	run := func(t *testing.T, cfg InitConfig, order *[]string) error {
		c := fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
			switch method {
			case "GetState":
				return &lnrpc.GetStateResponse{State: lnrpc.WalletState_NON_EXISTING}, nil
			case "GenSeed":
				if got := req.(*lnrpc.GenSeedRequest).AezeedPassphrase; string(got) != cfg.AEZEEDPassphrase {
					t.Errorf("GenSeed passphrase = %q", got)
				}
				*order = append(*order, "genseed")
				return &lnrpc.GenSeedResponse{CipherSeedMnemonic: words}, nil
			case "InitWallet":
				r := req.(*lnrpc.InitWalletRequest)
				if string(r.WalletPassword) != "secret-pass" || !slices.Equal(r.CipherSeedMnemonic, words) || r.StatelessInit ||
					string(r.AezeedPassphrase) != cfg.AEZEEDPassphrase || r.RecoveryWindow != max(cfg.RecoveryWindow, 0) {
					t.Error("wrong InitWallet request")
				}
				*order = append(*order, "initwallet")
				return &lnrpc.InitWalletResponse{}, nil
			}
			return nil, unexpected(t, method)
		}}.client(t)
		return c.handleWalletState(t.Context(), "secret-pass", cfg)
	}

	t.Run("aborts initwallet if seed persistence fails", func(t *testing.T) {
		var order []string
		err := run(t, InitConfig{PersistGeneratedSeed: func(context.Context, string) error {
			return errors.New("postgres unavailable")
		}}, &order)
		if err == nil || !slices.Equal(order, []string{"genseed"}) {
			t.Fatalf("err = %v, order = %v; InitWallet must not run", err, order)
		}
	})
	t.Run("persists seed strictly before initwallet", func(t *testing.T) {
		var order []string
		err := run(t, InitConfig{AEZEEDPassphrase: "seed-pass", PersistGeneratedSeed: func(_ context.Context, mnemonic string) error {
			if len(strings.Fields(mnemonic)) != 24 {
				t.Errorf("unexpected mnemonic word count: %d", len(strings.Fields(mnemonic)))
			}
			order = append(order, "persist_seed")
			return nil
		}}, &order)
		if err != nil || !slices.Equal(order, []string{"genseed", "persist_seed", "initwallet"}) {
			t.Fatalf("err = %v, order = %v", err, order)
		}
	})
	t.Run("restores a supplied seed", func(t *testing.T) {
		var order []string
		err := run(t, InitConfig{CipherSeedMnemonic: words, AEZEEDPassphrase: "seed-pass", RecoveryWindow: 2500}, &order)
		if err != nil || !slices.Equal(order, []string{"initwallet"}) {
			t.Fatalf("err = %v, order = %v", err, order)
		}
	})
}

func TestVerifyAndSubscribeChannelBackups(t *testing.T) {
	scb := []byte("encrypted-scb-v1")
	c := fakeServer{
		unary: func(_ context.Context, method string, req any) (any, error) {
			if r, ok := req.(*lnrpc.ChanBackupSnapshot); !ok || method != "VerifyChanBackup" || string(r.GetMultiChanBackup().GetMultiChanBackup()) != string(scb) {
				t.Errorf("unexpected verify payload: %s %v", method, req)
			}
			return &lnrpc.VerifyChanBackupResponse{}, nil
		},
		stream: func(_ string, stream grpc.ServerStream) error {
			if err := stream.SendMsg(&lnrpc.ChanBackupSnapshot{}); err != nil { // carries no backup
				return err
			}
			return stream.SendMsg(&lnrpc.ChanBackupSnapshot{MultiChanBackup: &lnrpc.MultiChanBackup{MultiChanBackup: scb, ChanPoints: []*lnrpc.ChannelPoint{{}}}})
		},
	}.client(t)
	if err := c.VerifyChannelBackups(t.Context(), scb); err != nil {
		t.Fatalf("VerifyChannelBackups: %v", err)
	}
	emitted := 0
	err := c.SubscribeChannelBackups(t.Context(), func(raw []byte, count int) {
		emitted++
		if string(raw) != string(scb) || count != 1 {
			t.Errorf("subscription emitted (%q, %d), want (%q, 1)", raw, count, scb)
		}
		raw[0] = 'X' // the callback owns its copy
	})
	if err == nil || emitted != 1 {
		t.Fatalf("ended stream: err=%v, backups=%d; want an error after one backup", err, emitted)
	}
	if raw, count := c.LastExportedChannelBackup(); string(raw) != string(scb) || count != 1 {
		t.Fatalf("cached backup = (%q, %d), want (%q, 1)", raw, count, scb)
	}
}

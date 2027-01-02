package lnd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/lightningnetwork/lnd/lnrpc"
)

// TestRealLND runs the client against the LND release from docker-compose.yml
// on a throwaway regtest chain. It needs Docker and about two minutes:
//
//	LND_REGTEST_DOCKER=1 go test ./internal/wallethub -run TestRealLND -v
func TestRealLND(t *testing.T) {
	if os.Getenv("LND_REGTEST_DOCKER") == "" {
		t.Skip("set LND_REGTEST_DOCKER=1 to test against LND in Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	chain := startRegtest(t)
	const password, seedPass = "wallet-secret-1", "seed-secret-2"

	// First start: no wallet, so New generates, persists and uses a seed.
	alice := chain.startLND("alice")
	var seed string
	if state := alice.waitState(ctx); state != "NON_EXISTING" {
		t.Fatalf("state before the wallet exists = %s", state)
	}
	a := alice.connect(ctx, password, InitConfig{AEZEEDPassphrase: seedPass, PersistGeneratedSeed: func(_ context.Context, words string) error {
		seed = words
		return nil
	}})
	if !a.WalletJustInitialized() || len(strings.Fields(seed)) != 24 || a.GeneratedCipherSeedMnemonic() != seed {
		t.Fatal("new wallet without a persisted seed")
	}
	info, err := a.NodeInfo(ctx)
	must(t, err)
	t.Logf("LND %s", info.Version)

	// Restart: the open client reconnects and unlocks.
	alice.restart()
	if state := alice.waitState(ctx); state != "LOCKED" {
		t.Fatalf("state after a restart = %s", state)
	}
	var unlocked bool
	eventually(t, "client reconnects and unlocks", func() bool {
		unlocked, err = a.UnlockIfLocked(ctx, password)
		return err == nil
	})
	if !unlocked {
		t.Fatal("locked wallet was not unlocked")
	}
	if again, err := a.UnlockIfLocked(ctx, password); again || err != nil {
		t.Fatalf("active wallet: unlocked=%v err=%v", again, err)
	}

	// Restart with a new client: a wrong password is a definite, secret-free error.
	alice.restart()
	alice.waitState(ctx)
	_, err = New(ctx, alice.host, alice.cert, alice.macaroon, "wrong-secret-3", InitConfig{})
	if !isInvalidPasswordError(err) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("wrong password: %v", err)
	}
	a = alice.connect(ctx, password, InitConfig{})
	if a.WalletJustInitialized() {
		t.Fatal("unlock reported as a new wallet")
	}

	// On-chain: receive, prepare, refuse, publish and find again.
	addr, err := a.NewAddress(ctx)
	must(t, err)
	chain.mine(110, addr)
	eventually(t, "confirmed balance", func() bool {
		b, err := a.OnChainBalance(ctx)
		return err == nil && SpendableConfirmedSat(b) > 5_000_000_000
	})
	if sat, err := a.ConfirmedBalanceForAddress(ctx, addr); err != nil || sat < 5_000_000_000 {
		t.Fatalf("balance of %s = %d, %v", addr, sat, err)
	}
	if rate, err := a.EstimateFeeRate(ctx, 6); err != nil || rate < 1 {
		t.Fatalf("fee rate = %d, %v", rate, err)
	}
	external := chain.newAddress()
	deadline := time.Now().Add(3 * time.Minute)
	if _, err := a.PrepareFunding(ctx, external, 700_000, 10, 5, deadline); err == nil {
		t.Fatal("fee cap ignored")
	}
	if b, err := a.OnChainBalance(ctx); err != nil || b.LockedBalance != 0 {
		t.Fatalf("refused funding kept its inputs locked: %v, %v", b, err)
	}
	funding, err := a.PrepareFunding(ctx, external, 700_000, 5_000, 5, deadline)
	must(t, err)
	if ok, err := a.PreparedFundingPublished(ctx, *funding); ok || err == nil {
		t.Fatalf("prepared funding is already published: %v, %v", ok, err)
	}
	must(t, a.PublishPreparedFundingWithLabel(ctx, *funding, "trade-1", deadline))
	if ok, err := a.PreparedFundingPublished(ctx, *funding); !ok || err != nil {
		t.Fatalf("published funding not found: %v, %v", ok, err)
	}
	if id, found, err := a.FindLabeledSend(ctx, external, 700_000, "trade-1"); id != funding.TxID || !found || err != nil {
		t.Fatalf("labeled send = %q, %v, %v", id, found, err)
	}
	sent, err := a.SendOnChainWithLabel(ctx, external, 60_000, 3, "relay-1")
	must(t, err)
	if id, found, err := a.FindOnChainSend(ctx, external, 60_000); id != sent || !found || err != nil {
		t.Fatalf("send = %q, %v, %v; want %s", id, found, err, sent)
	}
	chain.mine(1, external)

	// Channel between two nodes.
	bob := chain.startLND("bob")
	bob.waitState(ctx)
	b := bob.connect(ctx, password, InitConfig{})
	peer, err := b.NodeInfo(ctx)
	must(t, err)
	backups := make(chan int, 16)
	go func() { _ = a.SubscribeChannelBackups(ctx, func(_ []byte, count int) { backups <- count }) }()
	eventually(t, "peer connection", func() bool {
		_ = a.ConnectPeer(ctx, peer.IdentityPubkey, bob.name+":9735")
		peers, err := a.ListPeers(ctx)
		return err == nil && len(peers) == 1 && peers[0].PubKey == peer.IdentityPubkey
	})
	var opened *OpenChannelResponse
	eventually(t, "channel open", func() bool { // fails until both nodes are synced
		opened, err = a.OpenChannel(ctx, peer.IdentityPubkey, 1_000_000, 0, 5, 0, false)
		return err == nil
	})
	if pending, err := a.ListPendingChannels(ctx); err != nil || len(pending.PendingOpenChannels) != 1 {
		t.Fatalf("pending channels = %v, %v", pending, err)
	}
	chain.mine(6, external)
	point := fmt.Sprintf("%s:%d", opened.FundingTxid, opened.OutputIndex)
	eventually(t, "active channel", func() bool {
		channels, err := a.ListChannels(ctx)
		return err == nil && len(channels) == 1 && channels[0].Active && channels[0].ChannelPoint == point
	})

	// Payments: success, repetition, tracking, failure and unknown hashes.
	invoice, err := b.CreateInvoice(ctx, 25_000_000, "first", 600)
	must(t, err)
	var paid *PayInvoiceResponse
	eventually(t, "first payment", func() bool { // the router needs a moment to see the channel
		paid, err = a.PayInvoice(ctx, invoice.PaymentRequest, 10)
		return err == nil
	})
	if !bytes.Equal(paid.PaymentHash, invoice.RHash) || len(paid.PaymentPreimage) != 32 {
		t.Fatalf("payment = %v", paid)
	}
	if _, err := a.PayInvoice(ctx, invoice.PaymentRequest, 10); err == nil {
		t.Fatal("invoice paid twice")
	} else {
		t.Logf("second payment: %v", err)
	}
	if status, found, err := a.LookupLightningPayment(ctx, hex.EncodeToString(invoice.RHash)); status != "SUCCEEDED" || !found || err != nil {
		t.Fatalf("lookup = %q, %v, %v", status, found, err)
	}
	for _, tc := range []struct {
		msat int64
		want string
	}{{30_000_000, "SUCCEEDED"}, {2_000_000_000, "FAILED"}} { // the second exceeds the channel
		held, err := b.CreateInvoice(ctx, tc.msat, "held", 600)
		must(t, err)
		hash := hex.EncodeToString(held.RHash)
		if status, err := a.TrackHoldPayment(ctx, hash); status != "NOT_FOUND" || err != nil {
			t.Fatalf("unknown payment = %q, %v", status, err)
		}
		eventually(t, "payment "+tc.want, func() bool { // HoldPayment never pays a hash twice
			status, err := a.HoldPayment(ctx, held.PaymentRequest, hash, 10)
			return err == nil && status == tc.want
		})
	}
	if balance, err := b.ChannelBalance(ctx); err != nil || balance.GetLocalBalance().GetSat() != 55_000 {
		t.Fatalf("receiver balance = %v, %v; want 55000", balance, err)
	}

	// Channel backups.
	eventually(t, "backup subscription", func() bool { return len(backups) > 0 })
	must(t, a.ExportChannelBackup(ctx))
	scb, count := a.LastExportedChannelBackup()
	if count != 1 {
		t.Fatalf("backup contains %d channels", count)
	}
	must(t, a.VerifyChannelBackups(ctx, scb))
	broken := bytes.Clone(scb)
	broken[len(broken)-1] ^= 1
	var rejected *LNDAPIError
	if err := a.VerifyChannelBackups(ctx, broken); !errors.As(err, &rejected) {
		t.Fatalf("damaged backup: %v", err)
	}

	closed, err := a.CloseChannel(ctx, point, false, 5)
	must(t, err)
	chain.mine(6, external)
	eventually(t, "closed channel", func() bool {
		channels, err := a.ListChannels(ctx)
		return err == nil && len(channels) == 0 && chain.confirmed(closed.ClosingTxid)
	})

	// Disaster recovery: the seed and the backup alone bring everything back.
	var want int64
	eventually(t, "settled balance", func() bool {
		b, err := a.OnChainBalance(ctx)
		if err != nil {
			return false
		}
		want = b.ConfirmedBalance
		return b.UnconfirmedBalance == 0
	})
	chain.docker("stop", alice.name)
	if err := a.HealthCheck(ctx); err == nil || errors.As(err, &rejected) {
		t.Fatalf("stopped LND: %v; want no verdict", err)
	}
	carol := chain.startLND("carol")
	carol.waitState(ctx)
	c := carol.connect(ctx, password, InitConfig{
		CipherSeedMnemonic: strings.Fields(seed), AEZEEDPassphrase: seedPass, RecoveryWindow: 100,
		ChannelBackupRestore: scb, ChannelBackupRestoreCount: count,
	})
	if restored, err := c.NodeInfo(ctx); err != nil || restored.IdentityPubkey != info.IdentityPubkey {
		t.Fatalf("restored node = %v, %v", restored, err)
	}
	// The seed knows no channels, so only the backup can bring this one back.
	// LND 0.18 does not report how many it restored.
	eventually(t, "restored channel", func() bool {
		pending, err := c.ListPendingChannels(ctx)
		must(t, err)
		done, err := c.node.ClosedChannels(ctx, &lnrpc.ClosedChannelsRequest{})
		must(t, err)
		return strings.Contains(pending.String()+done.String(), opened.FundingTxid)
	})
	eventually(t, "recovered balance", func() bool {
		b, err := c.OnChainBalance(ctx)
		return err == nil && b.ConfirmedBalance == want
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(90 * time.Second); !ok(); time.Sleep(500 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for: %s", what)
		}
	}
}

// regtest is a private Bitcoin chain. Containers and network carry a random
// prefix, and only those are removed.
type regtest struct {
	t      *testing.T
	prefix string
}

func startRegtest(t *testing.T) *regtest {
	id := make([]byte, 4)
	_, _ = rand.Read(id)
	r := &regtest{t: t, prefix: "lnd-regtest-" + hex.EncodeToString(id)}
	r.docker("network", "create", r.prefix)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", r.prefix).Run() })
	r.run("bitcoind", "bitcoin/bitcoin:27.2", nil, "-regtest", "-server", "-txindex", "-fallbackfee=0.0001",
		"-rpcbind=0.0.0.0", "-rpcallowip=0.0.0.0/0", "-rpcuser=u", "-rpcpassword=p")
	r.bitcoin("-rpcwait", "createwallet", "miner")
	return r
}

func (r *regtest) docker(args ...string) string {
	r.t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *regtest) run(name, image string, options []string, args ...string) string {
	r.t.Helper()
	name = r.prefix + "-" + name
	r.t.Cleanup(func() {
		if r.t.Failed() {
			logs, _ := exec.Command("docker", "logs", "--tail", "25", name).CombinedOutput()
			r.t.Logf("%s:\n%s", name, logs)
		}
		_ = exec.Command("docker", "rm", "-f", "-v", name).Run()
	})
	r.docker(append(append([]string{"run", "-d", "--name", name, "--network", r.prefix}, options...), append([]string{image}, args...)...)...)
	return name
}

func (r *regtest) bitcoin(args ...string) string {
	r.t.Helper()
	return r.docker(append([]string{"exec", r.prefix + "-bitcoind", "bitcoin-cli", "-regtest", "-rpcuser=u", "-rpcpassword=p"}, args...)...)
}

func (r *regtest) mine(blocks int, address string) {
	r.t.Helper()
	r.bitcoin("generatetoaddress", fmt.Sprint(blocks), address)
}

func (r *regtest) newAddress() string { return r.bitcoin("getnewaddress") }

// confirmed reports whether a block contains txid.
func (r *regtest) confirmed(txid string) bool {
	return strings.Contains(r.bitcoin("getrawtransaction", txid, "1"), `"confirmations"`)
}

type regtestLND struct {
	*regtest
	name, host, cert, macaroon string
}

func (r *regtest) startLND(name string) *regtestLND {
	r.t.Helper()
	// A fixed host port survives restarts, unlike one chosen by Docker.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	must(r.t, err)
	host := free.Addr().String()
	_ = free.Close()
	dir := r.t.TempDir()
	node := &regtestLND{regtest: r, host: host, cert: filepath.Join(dir, "tls.cert"),
		macaroon: filepath.Join(dir, "data/chain/bitcoin/regtest/admin.macaroon")}
	node.name = r.run(name, "lightninglabs/lnd:v0.18.4-beta",
		[]string{"-p", host + ":10009", "-v", dir + ":/lnd", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())},
		"--lnddir=/lnd", "--bitcoin.active", "--bitcoin.regtest", "--bitcoin.node=bitcoind",
		"--bitcoind.rpchost="+r.prefix+"-bitcoind", "--bitcoind.rpcuser=u", "--bitcoind.rpcpass=p",
		"--bitcoind.rpcpolling", "--bitcoind.blockpollinginterval=1s", "--bitcoind.txpollinginterval=1s",
		"--rpclisten=0.0.0.0:10009", "--listen=0.0.0.0:9735", "--nobootstrap", "--trickledelay=50")
	return node
}

func (n *regtestLND) restart() {
	n.t.Helper()
	n.docker("restart", n.name)
}

// waitState waits until LND answers and returns its wallet state.
func (n *regtestLND) waitState(ctx context.Context) (state string) {
	n.t.Helper()
	eventually(n.t, "LND answers", func() bool {
		var err error
		state, err = ProbeState(ctx, n.host, n.cert)
		return err == nil && state != "WAITING_TO_START"
	})
	return state
}

func (n *regtestLND) connect(ctx context.Context, password string, cfg InitConfig) *Client {
	n.t.Helper()
	c, err := New(ctx, n.host, n.cert, n.macaroon, password, cfg)
	must(n.t, err)
	c.chain = &chaincfg.RegressionNetParams
	n.t.Cleanup(func() { _ = c.Close() })
	return c
}

package lnd

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"dexTakerController/internal/metrics"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"google.golang.org/grpc"
)

// Client talks to LND over gRPC.
type Client struct {
	conn     *grpc.ClientConn
	macaroon *macaroonCredential
	state    lnrpc.StateClient
	unlocker lnrpc.WalletUnlockerClient
	node     lnrpc.LightningClient
	wallet   walletrpc.WalletKitClient
	router   routerrpc.RouterClient
	// chain is the network funding addresses must belong to: always mainnet,
	// except in the regtest integration test.
	chain *chaincfg.Params

	coreReadyURL                string
	walletJustInitialized       bool
	generatedCipherSeedMnemonic []string
	backupMu                    sync.RWMutex
	lastExportedChannelBackup   []byte
	lastExportedChannelCount    int
}

// connect reads the TLS certificate and prepares a client without calling LND.
func connect(host, tlsCertPath string) (*Client, error) {
	macaroon := &macaroonCredential{}
	conn, err := dial(host, tlsCertPath, macaroon)
	if err != nil {
		return nil, fmt.Errorf("building LND client: %w", err)
	}
	return &Client{
		conn:     conn,
		macaroon: macaroon,
		state:    lnrpc.NewStateClient(conn),
		unlocker: lnrpc.NewWalletUnlockerClient(conn),
		node:     lnrpc.NewLightningClient(conn),
		wallet:   walletrpc.NewWalletKitClient(conn),
		router:   routerrpc.NewRouterClient(conn),
		chain:    &chaincfg.MainNetParams,
	}, nil
}

// Close drops the connection. Payments LND already accepted continue.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// InitConfig contains optional wallet initialization material for LND.
type InitConfig struct {
	// CoreReadyURL is the optional RPC proxy readiness endpoint, separate
	// from LND. Standalone setups without the proxy leave it empty.
	CoreReadyURL string
	// CipherSeedMnemonic is the cipher seed mnemonic value for the init config.
	CipherSeedMnemonic []string
	// AEZEEDPassphrase is the aezeedpassphrase value for the init config.
	AEZEEDPassphrase string
	// RecoveryWindow is the recovery window value for the init config.
	RecoveryWindow int32
	// ChannelBackupRestore is an optional static channel backup blob from Postgres.
	ChannelBackupRestore []byte
	// ChannelBackupRestoreCount is the channel count recorded alongside ChannelBackupRestore.
	ChannelBackupRestoreCount int
	// PersistGeneratedSeed, when set, is called with a newly generated 24-word
	// aezeed BEFORE InitWallet is called so wallet.db is never created
	// without a durable seed backup in Postgres.
	PersistGeneratedSeed func(ctx context.Context, mnemonic string) error
}

// New initialises the LND client, waits for LND to be reachable,
// handles first-boot wallet creation or unlock, then waits until
// LND is fully synced and ready.
//
// host:          LND's gRPC endpoint, see grpcTarget
// tlsCertPath:   path to LND's tls.cert file
// macaroonPath:  path to admin.macaroon file
// password:      plaintext wallet password
func New(
	ctx context.Context,
	host, tlsCertPath, macaroonPath, password string,
	initCfg InitConfig,
) (_ *Client, err error) {
	c, err := connect(host, tlsCertPath)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = c.Close()
		}
	}()
	c.coreReadyURL = strings.TrimSpace(initCfg.CoreReadyURL)

	// Load macaroon if it exists already (won't exist on very first boot
	// until after initwallet completes).
	_ = c.loadMacaroon(macaroonPath)

	// 1. Wait for LND to be reachable.
	fmt.Println("lnd: waiting for gRPC API...")
	if err := c.waitReachable(ctx); err != nil {
		return nil, fmt.Errorf("waiting for LND: %w", err)
	}

	// 2. Handle wallet state.
	if err := c.handleWalletState(ctx, password, initCfg); err != nil {
		return nil, err
	}

	// 3. Wait until RPC is available. SERVER_ACTIVE requires full chain
	// backend sync, which can lag when neutrino peers are slow, but wallet RPCs
	// are already available in RPC_ACTIVE.
	// LND can restart while we wait (it then comes back LOCKED), so this wait
	// re-unlocks instead of only polling; see waitReadyReunlocking.
	fmt.Println("lnd: waiting for RPC_ACTIVE or SERVER_ACTIVE...")
	if err := c.waitReadyReunlocking(ctx, password); err != nil {
		return nil, fmt.Errorf("waiting for LND RPC readiness: %w", err)
	}
	if err := c.waitMacaroon(ctx, macaroonPath); err != nil {
		return nil, fmt.Errorf("loading macaroon after LND RPC readiness: %w", err)
	}

	if err := c.syncChannelBackups(ctx, initCfg.ChannelBackupRestore, initCfg.ChannelBackupRestoreCount); err != nil {
		return nil, fmt.Errorf("syncing channel backups: %w", err)
	}

	fmt.Println("lnd: ready")
	return c, nil
}

// WalletJustInitialized reports whether this client run created a new wallet.
func (c *Client) WalletJustInitialized() bool {
	if c == nil {
		return false
	}
	return c.walletJustInitialized
}

// GeneratedCipherSeedMnemonic returns the aezeed LND generated during fresh wallet init.
func (c *Client) GeneratedCipherSeedMnemonic() string {
	if c == nil || len(c.generatedCipherSeedMnemonic) == 0 {
		return ""
	}
	return strings.Join(c.generatedCipherSeedMnemonic, " ")
}

// LastExportedChannelBackup returns the latest export from startup, ExportChannelBackup or the subscription.
func (c *Client) LastExportedChannelBackup() ([]byte, int) {
	if c == nil {
		return nil, 0
	}
	c.backupMu.RLock()
	defer c.backupMu.RUnlock()
	if len(c.lastExportedChannelBackup) == 0 {
		return nil, c.lastExportedChannelCount
	}
	out := make([]byte, len(c.lastExportedChannelBackup))
	copy(out, c.lastExportedChannelBackup)
	return out, c.lastExportedChannelCount
}

// ExportChannelBackup refreshes the static channel backup snapshot from LND.
func (c *Client) ExportChannelBackup(ctx context.Context) error {
	snapshot, err := c.node.ExportAllChannelBackups(ctx, &lnrpc.ChanBackupExportRequest{})
	if err != nil {
		return err
	}
	c.storeChannelBackup(multiBackup(snapshot))
	return nil
}

func (c *Client) storeChannelBackup(raw []byte, channelCount int) {
	c.backupMu.Lock()
	defer c.backupMu.Unlock()
	c.lastExportedChannelBackup = raw
	c.lastExportedChannelCount = channelCount
}

// UnlockIfLocked restores wallet RPC access after an LND restart. It is safe to
// call during an account health check: active wallets are left unchanged.
func (c *Client) UnlockIfLocked(ctx context.Context, password string) (bool, error) {
	if c == nil {
		return false, fmt.Errorf("LND client is not configured")
	}
	if strings.TrimSpace(password) == "" {
		return false, fmt.Errorf("LND wallet password is empty")
	}

	state, err := c.getState(ctx)
	if err != nil {
		return false, fmt.Errorf("getting LND wallet state: %w", err)
	}
	if state != "LOCKED" {
		return false, nil
	}
	if err := c.unlockWallet(ctx, password); err != nil {
		return true, fmt.Errorf("unlocking wallet: %w", err)
	}
	if err := c.waitState(ctx, "RPC_ACTIVE", "SERVER_ACTIVE"); err != nil {
		return true, fmt.Errorf("waiting for LND RPC readiness after unlock: %w", err)
	}
	return true, nil
}

// ── static channel backups ──────────────────────────────────────────────────────

func (c *Client) syncChannelBackups(ctx context.Context, restoreFrom []byte, restoreCount int) error {
	restore := func() error {
		// RestoreChannelBackups requires the chain backend and channel subsystem
		// to be active (SERVER_ACTIVE), not merely WalletUnlocker/RPC_ACTIVE.
		if state, err := c.getState(ctx); err == nil && state != "SERVER_ACTIVE" {
			fmt.Printf("lnd: state=%s, waiting for SERVER_ACTIVE before restoring channel backups...\n", state)
			if err := c.waitState(ctx, "SERVER_ACTIVE"); err != nil {
				return fmt.Errorf("wait for SERVER_ACTIVE before restore: %w", err)
			}
		}
		restored, err := c.RestoreChannelBackups(ctx, restoreFrom)
		if err != nil {
			return fmt.Errorf("restore channel backups: %w", err)
		}
		fmt.Printf("lnd: restored %d channel backup(s) from database\n", restored)
		return nil
	}

	if c.walletJustInitialized && len(restoreFrom) > 0 {
		if err := restore(); err != nil {
			return err
		}
		return c.ExportChannelBackup(ctx)
	}
	if err := c.ExportChannelBackup(ctx); err != nil {
		return err
	}
	// If LND crashed between initwallet and RestoreChannelBackups, the wallet
	// restarts LOCKED (walletJustInitialized=false) with zero channels while
	// Postgres still holds a non-empty SCB. Retry restore automatically.
	if !c.walletJustInitialized && len(restoreFrom) > 0 && restoreCount > 0 {
		_, liveCount := c.LastExportedChannelBackup()
		if liveCount == 0 {
			if err := restore(); err != nil {
				return err
			}
			return c.ExportChannelBackup(ctx)
		}
	}
	return nil
}

// VerifyChannelBackups asks LND to cryptographically validate a stored
// multi-channel SCB against the active wallet's channels.
func (c *Client) VerifyChannelBackups(ctx context.Context, multiChanBackup []byte) error {
	if c == nil {
		return fmt.Errorf("LND client is not configured")
	}
	if len(multiChanBackup) == 0 {
		return fmt.Errorf("multi-channel backup is empty")
	}
	_, err := c.node.VerifyChanBackup(ctx, &lnrpc.ChanBackupSnapshot{
		MultiChanBackup: &lnrpc.MultiChanBackup{MultiChanBackup: multiChanBackup},
	})
	return err
}

// SubscribeChannelBackups invokes onBackup whenever LND emits a new static
// channel backup (channel open, close, or funding update). It returns when ctx
// is cancelled or the stream ends.
func (c *Client) SubscribeChannelBackups(ctx context.Context, onBackup func(raw []byte, channelCount int)) error {
	if c == nil || c.conn == nil {
		return fmt.Errorf("LND client is not configured")
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	const method = "lnrpc.Lightning/SubscribeChannelBackups"
	stream, err := c.node.SubscribeChannelBackups(streamCtx, &lnrpc.ChannelBackupSubscription{})
	if err != nil {
		return callError(method, err)
	}
	for {
		snapshot, err := stream.Recv()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return streamError(method, err)
		}
		raw, count := multiBackup(snapshot)
		if len(raw) == 0 {
			continue
		}
		c.storeChannelBackup(raw, count)
		if onBackup != nil {
			onBackup(bytes.Clone(raw), count)
		}
	}
}

// RestoreChannelBackups restores channel funds from a multi-channel backup blob.
func (c *Client) RestoreChannelBackups(ctx context.Context, multiChanBackup []byte) (uint32, error) {
	if len(multiChanBackup) == 0 {
		return 0, fmt.Errorf("multi-channel backup is empty")
	}
	resp, err := c.node.RestoreChannelBackups(ctx, &lnrpc.RestoreChanBackupRequest{
		Backup: &lnrpc.RestoreChanBackupRequest_MultiChanBackup{MultiChanBackup: multiChanBackup},
	})
	if err != nil {
		return 0, err
	}
	return resp.NumRestored, nil
}

// multiBackup returns the encrypted multi-channel blob and its channel count.
func multiBackup(snapshot *lnrpc.ChanBackupSnapshot) ([]byte, int) {
	raw := snapshot.GetMultiChanBackup().GetMultiChanBackup()
	count := len(snapshot.GetMultiChanBackup().GetChanPoints())
	if count == 0 && len(raw) > 0 {
		count = len(snapshot.GetSingleChanBackups().GetChanBackups())
	}
	return raw, count
}

// ── startup ───────────────────────────────────────────────────────────────────

func (c *Client) handleWalletState(
	ctx context.Context,
	password string,
	initCfg InitConfig,
) error {
	for {
		state, err := c.getState(ctx)
		if err != nil {
			return fmt.Errorf("getting state: %w", err)
		}

		switch state {
		case "NON_EXISTING":
			if err := c.checkCoreReady(ctx); err != nil {
				return err
			}
			cfg := initCfg
			if cfg.HasRestoreSecret() {
				fmt.Println("lnd: no wallet found, restoring from supplied wallet secret...")
				if err := cfg.Validate(); err != nil {
					return err
				}
			} else {
				fmt.Println("lnd: no wallet found, generating new aezeed cipher seed...")
				mnemonic, err := c.genSeed(ctx, cfg.AEZEEDPassphrase)
				if err != nil {
					return fmt.Errorf("generating cipher seed: %w", err)
				}
				if cfg.PersistGeneratedSeed != nil {
					if err := cfg.PersistGeneratedSeed(ctx, strings.Join(mnemonic, " ")); err != nil {
						return fmt.Errorf("persisting generated cipher seed before wallet init: %w", err)
					}
				}
				cfg.CipherSeedMnemonic = mnemonic
				c.generatedCipherSeedMnemonic = append([]string(nil), mnemonic...)
			}
			if err := c.initWallet(ctx, password, cfg); err != nil {
				return fmt.Errorf("initialising wallet: %w", err)
			}
			c.walletJustInitialized = true
			return nil

		case "LOCKED":
			fmt.Println("lnd: wallet locked, unlocking...")
			if err := c.unlockWallet(ctx, password); err != nil {
				return fmt.Errorf("unlocking wallet: %w", err)
			}
			return nil

		case "WAITING_TO_START", "UNLOCKED":
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
				continue
			}

		case "SERVER_ACTIVE", "RPC_ACTIVE":
			return nil

		default:
			return fmt.Errorf("unexpected LND state: %s", state)
		}
	}
}

// HasRestoreSecret reports whether init should recover an existing wallet root.
func (cfg InitConfig) HasRestoreSecret() bool {
	return len(cfg.CipherSeedMnemonic) > 0
}

// Validate validates restore configuration when a wallet secret is supplied.
func (cfg InitConfig) Validate() error {
	if len(cfg.CipherSeedMnemonic) > 0 && len(cfg.CipherSeedMnemonic) != 24 {
		return fmt.Errorf("cipher seed mnemonic must contain 24 words, got %d", len(cfg.CipherSeedMnemonic))
	}
	return nil
}

func (c *Client) genSeed(ctx context.Context, aezeedPassphrase string) ([]string, error) {
	req := &lnrpc.GenSeedRequest{}
	if strings.TrimSpace(aezeedPassphrase) != "" {
		req.AezeedPassphrase = []byte(aezeedPassphrase)
	}
	resp, err := c.unlocker.GenSeed(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(resp.CipherSeedMnemonic) != 24 {
		return nil, fmt.Errorf("genseed returned %d words, want 24", len(resp.CipherSeedMnemonic))
	}
	return resp.CipherSeedMnemonic, nil
}

func (c *Client) initWallet(ctx context.Context, password string, cfg InitConfig) error {
	req := &lnrpc.InitWalletRequest{WalletPassword: []byte(password)}
	if len(cfg.CipherSeedMnemonic) > 0 {
		req.CipherSeedMnemonic = cfg.CipherSeedMnemonic
		req.AezeedPassphrase = []byte(cfg.AEZEEDPassphrase)
		req.RecoveryWindow = max(cfg.RecoveryWindow, 0)
	}
	_, err := c.unlocker.InitWallet(ctx, req)
	return err
}

func (c *Client) waitReachable(ctx context.Context) error {
	for {
		_, err := c.getState(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
			fmt.Printf("lnd: not reachable yet (%v), retrying...\n", err)
		}
	}
}

func (c *Client) waitState(ctx context.Context, targets ...string) error {
	targetSet := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		targetSet[target] = struct{}{}
	}
	for {
		state, err := c.getState(ctx)
		if err != nil {
			return err
		}
		if _, ok := targetSet[state]; ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
			fmt.Printf("lnd: state=%s, waiting for one of %s...\n", state, strings.Join(targets, ", "))
		}
	}
}

// Startup readiness tuning. Package vars so tests can shrink them.
var (
	// readyPollInterval is how often waitReadyReunlocking polls the wallet state.
	readyPollInterval = 3 * time.Second
	// reunlockBaseBackoff / reunlockMaxBackoff bound the delay between
	// consecutive re-unlock attempts (doubling).
	reunlockBaseBackoff = 5 * time.Second
	reunlockMaxBackoff  = 60 * time.Second
	// reunlockMaxPerWindow caps re-unlock attempts within reunlockWindow.
	reunlockMaxPerWindow = 3
	reunlockWindow       = time.Minute
	// newWalletGrace is how long LND may still report NON_EXISTING after
	// InitWallet: it answers that call shortly before it changes state.
	newWalletGrace = 30 * time.Second
	// readyWaitLogEvery throttles the "still waiting" log line while the
	// state does not change.
	readyWaitLogEvery = time.Minute
)

// ErrLNDWalletMissing is returned when LND reports NON_EXISTING after the
// wallet was expected to exist (e.g. its data directory was wiped).
var ErrLNDWalletMissing = errors.New("LND reports no wallet (NON_EXISTING)")

// waitReadyReunlocking waits until LND serves wallet RPCs (RPC_ACTIVE or
// SERVER_ACTIVE). Unlike waitState it recovers from an LND restart during
// bootstrap: when LND comes back LOCKED it unlocks again, with exponential
// backoff and at most reunlockMaxPerWindow attempts per reunlockWindow. A
// rejected password is returned immediately (retrying cannot fix it), and
// NON_EXISTING returns ErrLNDWalletMissing so the caller re-runs bootstrap
// instead of waiting forever. Only a wallet created moments ago gets
// newWalletGrace first: a re-run would generate a second seed or forget that
// channel backups still have to be restored. The password is never logged.
func (c *Client) waitReadyReunlocking(ctx context.Context, password string) error {
	var attempts []time.Time
	backoff := reunlockBaseBackoff
	// The caller may have just unlocked; give LND one backoff before the first
	// re-unlock so a slow LOCKED→UNLOCKED transition is not mistaken for a restart.
	nextUnlockAt := time.Now().Add(reunlockBaseBackoff)
	started := time.Now()
	lastState := ""
	var lastLog time.Time

	for {
		state, err := c.getState(ctx)
		if err != nil {
			return err
		}
		switch state {
		case "RPC_ACTIVE", "SERVER_ACTIVE":
			return nil
		case "NON_EXISTING":
			if !c.walletJustInitialized || time.Since(started) >= newWalletGrace {
				return ErrLNDWalletMissing
			}
		case "LOCKED":
			now := time.Now()
			attempts = pruneBefore(attempts, now.Add(-reunlockWindow))
			if strings.TrimSpace(password) != "" && !now.Before(nextUnlockAt) && len(attempts) < reunlockMaxPerWindow {
				attempts = append(attempts, now)
				fmt.Printf("lnd: wallet LOCKED again while waiting for RPC (LND restarted?), re-unlocking (attempt %d/%d per %s)\n",
					len(attempts), reunlockMaxPerWindow, reunlockWindow)
				if err := c.unlockWallet(ctx, password); err != nil {
					if errors.Is(err, errCoreUnavailable) || isInvalidPasswordError(err) {
						return fmt.Errorf("re-unlocking wallet: %w", err)
					}
					fmt.Printf("lnd: re-unlock failed: %v; next attempt in >= %s\n", err, backoff)
				}
				nextUnlockAt = now.Add(backoff)
				backoff *= 2
				if backoff > reunlockMaxBackoff {
					backoff = reunlockMaxBackoff
				}
				lastState = ""
			}
		}
		if state != lastState || time.Since(lastLog) >= readyWaitLogEvery {
			fmt.Printf("lnd: state=%s, waiting for one of RPC_ACTIVE, SERVER_ACTIVE...\n", state)
			lastState = state
			lastLog = time.Now()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readyPollInterval):
		}
	}
}

func pruneBefore(ts []time.Time, cutoff time.Time) []time.Time {
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}

// isInvalidPasswordError reports whether LND rejected the wallet password.
func isInvalidPasswordError(err error) bool {
	var apiErr *LNDAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	detail := strings.ToLower(apiErr.Detail)
	return strings.Contains(detail, "invalid passphrase") || strings.Contains(detail, "invalid password")
}

func (c *Client) getState(ctx context.Context) (string, error) {
	resp, err := c.state.GetState(ctx, &lnrpc.GetStateRequest{})
	if err != nil {
		return "", err
	}
	state := resp.State.String()
	metrics.SetLNDWalletState(state)
	return state, nil
}

// ProbeState reports LND's wallet state (NON_EXISTING, LOCKED, RPC_ACTIVE, …) without
// needing a macaroon or an initialized client. LND's State service answers
// before any wallet exists, so this works on first boot.
func ProbeState(ctx context.Context, host, tlsCertPath string) (string, error) {
	c, err := connect(host, tlsCertPath)
	if err != nil {
		return "", err
	}
	defer c.Close()
	return c.getState(ctx)
}

var errCoreUnavailable = errors.New("waiting for Bitcoin Core RPC before LND wallet initialization or unlock")

// LND exits after unlock if its chain backend is unreachable. Let the
// bootstrap supervisor retry the cached probe instead of restarting LND.
// Never send LND credentials or follow redirects to another endpoint.
func (c *Client) checkCoreReady(ctx context.Context) error {
	if c.coreReadyURL == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.coreReadyURL, nil)
	if err != nil {
		return fmt.Errorf("%w: invalid readiness URL", errCoreUnavailable)
	}
	client := http.Client{
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: readiness probe unreachable", errCoreUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: readiness HTTP %d", errCoreUnavailable, resp.StatusCode)
	}
	return nil
}

func (c *Client) unlockWallet(ctx context.Context, password string) error {
	if err := c.checkCoreReady(ctx); err != nil {
		return err
	}
	_, err := c.unlocker.UnlockWallet(ctx, &lnrpc.UnlockWalletRequest{WalletPassword: []byte(password)})
	return err
}

func (c *Client) loadMacaroon(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	c.macaroon.hex = hex.EncodeToString(data)
	return nil
}

func (c *Client) waitMacaroon(ctx context.Context, path string) error {
	for {
		err := c.loadMacaroon(path)
		if err == nil {
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
}

// ── on-chain ──────────────────────────────────────────────────────────────────

// OnChainBalanceResponse contains LND wallet balance totals in satoshis.
type OnChainBalanceResponse = lnrpc.WalletBalanceResponse

// SpendableConfirmedSat returns confirmed on-chain satoshis minus LND's
// anchor-channel reserve and locked UTXOs (floored at 0).
func SpendableConfirmedSat(b *OnChainBalanceResponse) int64 {
	return max(b.GetConfirmedBalance()-b.GetLockedBalance()-b.GetReservedBalanceAnchorChan(), 0)
}

// NewAddress generates a new on-chain bech32 address.
func (c *Client) NewAddress(ctx context.Context) (string, error) {
	resp, err := c.node.NewAddress(ctx, &lnrpc.NewAddressRequest{Type: lnrpc.AddressType_WITNESS_PUBKEY_HASH})
	if err != nil {
		return "", err
	}
	return resp.Address, nil
}

// OnChainBalance returns the on-chain wallet balance.
func (c *Client) OnChainBalance(ctx context.Context) (*OnChainBalanceResponse, error) {
	return c.node.WalletBalance(ctx, &lnrpc.WalletBalanceRequest{})
}

// ConfirmedBalanceForAddress returns the confirmed satoshi balance held by a single
// wallet address, summing the wallet's confirmed UTXOs that pay to it. Used by the
// second-leg worker to watch the hub address for an incoming CEX withdrawal.
func (c *Client) ConfirmedBalanceForAddress(ctx context.Context, address string) (int64, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return 0, errors.New("address is required")
	}
	// min_confs=1 → confirmed only; max_confs caps the range (LND requires it set).
	resp, err := c.node.ListUnspent(ctx, &lnrpc.ListUnspentRequest{MinConfs: 1, MaxConfs: math.MaxInt32})
	if err != nil {
		return 0, err
	}
	var total int64
	for _, u := range resp.Utxos {
		if strings.EqualFold(u.Address, address) {
			total += u.AmountSat
		}
	}
	return total, nil
}

// HealthCheck verifies that the wallet client can reach LND.
func (c *Client) HealthCheck(ctx context.Context) error {
	if c == nil {
		return errors.New("LND client is not initialized")
	}
	if _, err := c.OnChainBalance(ctx); err != nil {
		return fmt.Errorf("LND wallet health check failed: %w", err)
	}
	return nil
}

// SendOnChain sends BTC on-chain.
func (c *Client) SendOnChain(
	ctx context.Context,
	toAddress string,
	amountSat, satPerVbyte int64,
) (string, error) {
	return c.SendOnChainWithLabel(ctx, toAddress, amountSat, satPerVbyte, "")
}

// SendOnChainWithLabel records a caller-supplied reference in LND wallet history.
func (c *Client) SendOnChainWithLabel(ctx context.Context, toAddress string, amountSat, satPerVbyte int64, label string) (string, error) {
	// Converting a negative rate to LND's unsigned field would make it huge.
	if satPerVbyte < 0 {
		return "", fmt.Errorf("negative on-chain fee rate: %d", satPerVbyte)
	}
	resp, err := c.node.SendCoins(ctx, &lnrpc.SendCoinsRequest{
		Addr:        toAddress,
		Amount:      amountSat,
		SatPerVbyte: uint64(satPerVbyte),
		Label:       label,
	})
	if err != nil {
		return "", err
	}
	return resp.Txid, nil
}

// ── lightning ─────────────────────────────────────────────────────────────────

type (
	// CreateInvoiceResponse carries the BOLT11 invoice and its raw payment hash.
	CreateInvoiceResponse = lnrpc.AddInvoiceResponse
	// PayInvoiceResponse is a completed payment.
	PayInvoiceResponse = lnrpc.SendResponse
	// ChannelBalanceResponse sums the balances of all channels.
	ChannelBalanceResponse = lnrpc.ChannelBalanceResponse
)

// DecodedInvoice is LND's decoded BOLT11 payment request.
type DecodedInvoice struct {
	Destination  string `json:"destination"`
	PaymentHash  string `json:"payment_hash"`
	NumSatoshis  string `json:"num_satoshis"`
	NumMSatoshis string `json:"num_msat"`
	Timestamp    string `json:"timestamp"`
	Expiry       string `json:"expiry"`
}

// CreateInvoice creates a Lightning invoice to receive a payment.
func (c *Client) CreateInvoice(
	ctx context.Context,
	amountMsat int64,
	memo string,
	expirySeconds int64,
) (*CreateInvoiceResponse, error) {
	return c.addInvoice(ctx, &lnrpc.Invoice{ValueMsat: amountMsat, Memo: memo, Expiry: expirySeconds})
}

// CreateRoutableInvoice is CreateInvoice with route hints for private
// channels. Use it when an external payer (e.g. a swap service) must reach
// this node through an unannounced LSP channel.
func (c *Client) CreateRoutableInvoice(
	ctx context.Context,
	amountMsat int64,
	memo string,
	expirySeconds int64,
) (*CreateInvoiceResponse, error) {
	return c.addInvoice(ctx, &lnrpc.Invoice{ValueMsat: amountMsat, Memo: memo, Expiry: expirySeconds, Private: true})
}

func (c *Client) addInvoice(ctx context.Context, invoice *lnrpc.Invoice) (*CreateInvoiceResponse, error) {
	if invoice.Expiry == 0 {
		invoice.Expiry = 3600
	}
	return c.node.AddInvoice(ctx, invoice)
}

// EstimateFeeRate returns LND's on-chain fee estimate for confirmation within
// confTarget blocks, rounded up to whole sat/vB (walletrpc EstimateFee).
func (c *Client) EstimateFeeRate(ctx context.Context, confTarget int) (int64, error) {
	if confTarget < 1 {
		confTarget = 2
	}
	resp, err := c.wallet.EstimateFee(ctx, &walletrpc.EstimateFeeRequest{ConfTarget: int32(min(confTarget, math.MaxInt32))})
	if err != nil {
		return 0, err
	}
	if resp.SatPerKw <= 0 {
		return 0, fmt.Errorf("LND returned an invalid fee estimate %d", resp.SatPerKw)
	}
	return satPerKwToSatPerVByte(resp.SatPerKw), nil
}

// satPerKwToSatPerVByte converts weight-unit fee rates to whole sat/vB,
// rounding up so the resulting rate never falls below the estimate.
func satPerKwToSatPerVByte(perKw int64) int64 {
	return (perKw*4 + 999) / 1000
}

// PayInvoice pays a BOLT11 Lightning invoice and waits for the result. Only
// "payment failed" and *LNDAPIError errors are LND's own verdict. After any
// other error the payment may still be in flight, see callError.
func (c *Client) PayInvoice(
	ctx context.Context,
	paymentRequest string,
	feeLimitSat int64,
) (*PayInvoiceResponse, error) {
	if feeLimitSat < 0 {
		return nil, fmt.Errorf("negative routing fee limit: %d", feeLimitSat)
	}
	resp, err := c.node.SendPaymentSync(ctx, &lnrpc.SendRequest{
		PaymentRequest: paymentRequest,
		FeeLimit:       &lnrpc.FeeLimit{Limit: &lnrpc.FeeLimit_Fixed{Fixed: feeLimitSat}},
	})
	if err != nil {
		return nil, err
	}
	if resp.PaymentError != "" {
		return nil, fmt.Errorf("payment failed: %s", resp.PaymentError)
	}
	return resp, nil
}

// DecodeInvoice decodes and cryptographically verifies a Bitcoin mainnet
// BOLT-11 invoice locally using LND's official zpay32 package.
func (c *Client) DecodeInvoice(_ context.Context, paymentRequest string) (*DecodedInvoice, error) {
	return DecodeBOLT11(paymentRequest)
}

// ChannelBalance returns the Lightning channel balance.
func (c *Client) ChannelBalance(ctx context.Context) (*ChannelBalanceResponse, error) {
	return c.node.ChannelBalance(ctx, &lnrpc.ChannelBalanceRequest{})
}

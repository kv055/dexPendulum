package lnd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeLND simulates LND's WalletUnlocker state machine.
type fakeLND struct {
	mu       sync.Mutex
	password string
	state    lnrpc.WalletState
	// restartAfterUnlock: on the first successful unlock the node reports
	// UNLOCKED for one poll, then "restarts" and comes back LOCKED.
	restartAfterUnlock bool
	// unlockErr forces UnlockWallet to fail with this LND message.
	unlockErr string
	unlocks   int
	restarted bool
}

func (f *fakeLND) server(t *testing.T) fakeServer {
	return fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch method {
		case "GetState":
			if f.state == lnrpc.WalletState_UNLOCKED {
				if f.restartAfterUnlock && !f.restarted {
					f.restarted = true
					f.state = lnrpc.WalletState_LOCKED
				} else {
					f.state = lnrpc.WalletState_RPC_ACTIVE
				}
			}
			return &lnrpc.GetStateResponse{State: f.state}, nil
		case "UnlockWallet":
			f.unlocks++
			if f.unlockErr != "" {
				return nil, errors.New(f.unlockErr)
			}
			if string(req.(*lnrpc.UnlockWalletRequest).WalletPassword) != f.password {
				return nil, errors.New("invalid passphrase for master public key")
			}
			if f.state != lnrpc.WalletState_LOCKED {
				return nil, status.Error(codes.Unimplemented, "wallet already unlocked")
			}
			f.state = lnrpc.WalletState_UNLOCKED
			return &lnrpc.UnlockWalletResponse{}, nil
		case "ExportAllChannelBackups":
			return &lnrpc.ChanBackupSnapshot{}, nil
		}
		return nil, unexpected(t, method)
	}}
}

func (f *fakeLND) unlockCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unlocks
}

func fastReadyTiming(t *testing.T) {
	t.Helper()
	prev := []any{readyPollInterval, reunlockBaseBackoff, reunlockMaxBackoff, reunlockMaxPerWindow, reunlockWindow}
	readyPollInterval = 2 * time.Millisecond
	reunlockBaseBackoff = 5 * time.Millisecond
	reunlockMaxBackoff = 20 * time.Millisecond
	reunlockMaxPerWindow = 3
	reunlockWindow = time.Minute
	t.Cleanup(func() {
		readyPollInterval = prev[0].(time.Duration)
		reunlockBaseBackoff = prev[1].(time.Duration)
		reunlockMaxBackoff = prev[2].(time.Duration)
		reunlockMaxPerWindow = prev[3].(int)
		reunlockWindow = prev[4].(time.Duration)
	})
}

func TestNewReunlocksWhenLNDRestartsLockedDuringStartup(t *testing.T) {
	fastReadyTiming(t)
	fake := &fakeLND{password: "correct horse", state: lnrpc.WalletState_LOCKED, restartAfterUnlock: true}
	addr, certPath, _ := fake.server(t).start(t)
	macPath := filepath.Join(t.TempDir(), "admin.macaroon")
	if err := os.WriteFile(macPath, []byte("mac"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := New(ctx, addr, certPath, macPath, "correct horse", InitConfig{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer client.Close()
	if got := fake.unlockCount(); got != 2 {
		t.Fatalf("unlock calls = %d, want 2 (initial + re-unlock after restart)", got)
	}
}

func TestWalletWaitsForCoreBeforeUnlockAndRecovers(t *testing.T) {
	fastReadyTiming(t)
	reunlockBaseBackoff = 0
	var ready atomic.Bool
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/readyz" || r.Header.Get("Authorization") != "" ||
			r.Header.Get("Grpc-Metadata-Macaroon") != "" || r.ContentLength != 0 {
			t.Error("unexpected request to Bitcoin RPC readiness endpoint")
		}
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer probe.Close()
	fake := &fakeLND{password: "pw", state: lnrpc.WalletState_LOCKED}
	client := fake.server(t).client(t)
	client.macaroon.hex = "private"
	client.coreReadyURL = probe.URL + "/readyz"
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := client.handleWalletState(ctx, "pw", InitConfig{}); !errors.Is(err, errCoreUnavailable) {
		t.Fatalf("initial unlock: %v", err)
	}
	if err := client.waitReadyReunlocking(ctx, "pw"); !errors.Is(err, errCoreUnavailable) {
		t.Fatalf("restart unlock: %v", err)
	}
	if _, err := client.UnlockIfLocked(ctx, "pw"); !errors.Is(err, errCoreUnavailable) {
		t.Fatalf("manual unlock: %v", err)
	}
	if fake.unlockCount() != 0 {
		t.Fatal("sent a wallet password while Core was offline")
	}
	ready.Store(true)
	if err := client.handleWalletState(ctx, "pw", InitConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := client.waitReadyReunlocking(ctx, "pw"); err != nil || fake.unlockCount() != 1 {
		t.Fatalf("recovery: unlocks=%d err=%v", fake.unlockCount(), err)
	}
	ready.Store(false)
	if err := client.handleWalletState(ctx, "pw", InitConfig{}); err != nil {
		t.Fatalf("an active wallet should remain accessible: %v", err)
	}
}

func TestWalletDoesNotGenerateSeedWhenCoreProbeUnreachable(t *testing.T) {
	probe := httptest.NewServer(http.NotFoundHandler())
	probe.Close()
	fake := &fakeLND{state: lnrpc.WalletState_NON_EXISTING}
	client := fake.server(t).client(t)
	client.coreReadyURL = probe.URL + "/readyz"
	if err := client.handleWalletState(t.Context(), "pw", InitConfig{}); !errors.Is(err, errCoreUnavailable) {
		t.Fatalf("wallet creation: %v", err)
	}
}

func TestWaitReadyReunlockingWrongPasswordFailsFast(t *testing.T) {
	fastReadyTiming(t)
	reunlockBaseBackoff = 0
	fake := &fakeLND{password: "right", state: lnrpc.WalletState_LOCKED}
	client := fake.server(t).client(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := client.waitReadyReunlocking(ctx, "s3cret-wrong")
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitReadyReunlocking() error = %v, want invalid password error", err)
	}
	if !isInvalidPasswordError(err) {
		t.Fatalf("error %v not recognised as invalid password", err)
	}
	if strings.Contains(err.Error(), "s3cret-wrong") {
		t.Fatalf("error leaks password: %v", err)
	}
	if got := fake.unlockCount(); got != 1 {
		t.Fatalf("unlock calls = %d, want 1 (no retry on wrong password)", got)
	}
}

func TestWaitReadyReunlockingCapsAttemptsPerWindow(t *testing.T) {
	fastReadyTiming(t)
	reunlockBaseBackoff = 0
	reunlockMaxBackoff = 0
	fake := &fakeLND{password: "pw", state: lnrpc.WalletState_LOCKED, unlockErr: "transient backend error"}
	client := fake.server(t).client(t)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := client.waitReadyReunlocking(ctx, "pw")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitReadyReunlocking() error = %v, want context deadline", err)
	}
	if got := fake.unlockCount(); got != reunlockMaxPerWindow {
		t.Fatalf("unlock calls = %d, want cap %d within window", got, reunlockMaxPerWindow)
	}
}

// Real LND answers InitWallet a moment before it leaves NON_EXISTING.
func TestNewWalletIsNotMistakenForAMissingOne(t *testing.T) {
	fastReadyTiming(t)
	var calls []string
	polls := 0
	server := fakeServer{unary: func(_ context.Context, method string, _ any) (any, error) {
		if method != "GetState" {
			calls = append(calls, method)
		}
		switch method {
		case "GetState":
			if slices.Contains(calls, "InitWallet") {
				polls++
			}
			if polls > 3 {
				return &lnrpc.GetStateResponse{State: lnrpc.WalletState_SERVER_ACTIVE}, nil
			}
			return &lnrpc.GetStateResponse{State: lnrpc.WalletState_NON_EXISTING}, nil
		case "InitWallet":
			return &lnrpc.InitWalletResponse{}, nil
		case "RestoreChannelBackups":
			return &lnrpc.RestoreBackupResponse{NumRestored: 1}, nil
		case "ExportAllChannelBackups":
			return &lnrpc.ChanBackupSnapshot{}, nil
		}
		return nil, unexpected(t, method)
	}}
	addr, certPath, _ := server.start(t)
	macPath := filepath.Join(t.TempDir(), "admin.macaroon")
	if err := os.WriteFile(macPath, []byte("mac"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := New(t.Context(), addr, certPath, macPath, "pw", InitConfig{
		CipherSeedMnemonic: slices.Repeat([]string{"word"}, 24), ChannelBackupRestore: []byte("scb"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if got := strings.Join(calls, ","); got != "InitWallet,RestoreChannelBackups,ExportAllChannelBackups" {
		t.Fatalf("calls = %s", got)
	}

	// A wallet that stays missing is still reported.
	newWalletGrace = 0
	t.Cleanup(func() { newWalletGrace = 30 * time.Second })
	missing := (&fakeLND{state: lnrpc.WalletState_NON_EXISTING}).server(t).client(t)
	missing.walletJustInitialized = true
	if err := missing.waitReadyReunlocking(t.Context(), "pw"); !errors.Is(err, ErrLNDWalletMissing) {
		t.Fatalf("err = %v, want ErrLNDWalletMissing", err)
	}
}

func TestWaitReadyReunlockingNonExistingReturnsError(t *testing.T) {
	fastReadyTiming(t)
	fake := &fakeLND{state: lnrpc.WalletState_NON_EXISTING}
	client := fake.server(t).client(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.waitReadyReunlocking(ctx, "pw"); !errors.Is(err, ErrLNDWalletMissing) {
		t.Fatalf("waitReadyReunlocking() error = %v, want ErrLNDWalletMissing", err)
	}
	if got := fake.unlockCount(); got != 0 {
		t.Fatalf("unlock calls = %d, want 0", got)
	}
}

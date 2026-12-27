package lnd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLND simulates LND's WalletUnlocker state machine over REST.
type fakeLND struct {
	mu       sync.Mutex
	password string
	state    string
	// restartAfterUnlock: on the first successful unlock the node reports
	// UNLOCKED for one poll, then "restarts" and comes back LOCKED.
	restartAfterUnlock bool
	// unlockErr forces /v1/unlockwallet to fail with this LND message.
	unlockErr     string
	unlocks       int
	unlockedPolls int
	restarted     bool
}

func (f *fakeLND) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/state":
			if f.state == "UNLOCKED" {
				f.unlockedPolls++
				if f.restartAfterUnlock && !f.restarted {
					f.restarted = true
					f.state = "LOCKED"
				} else if f.unlockedPolls > 0 {
					f.state = "RPC_ACTIVE"
				}
			}
			_ = json.NewEncoder(w).Encode(stateResponse{State: f.state})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/unlockwallet":
			f.unlocks++
			var req unlockRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			pw, _ := base64.StdEncoding.DecodeString(req.WalletPassword)
			if f.unlockErr != "" {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 2, "message": f.unlockErr})
				return
			}
			if string(pw) != f.password {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 2, "message": "invalid passphrase for master public key"})
				return
			}
			if f.state != "LOCKED" {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 12, "message": "wallet already unlocked"})
				return
			}
			f.state = "UNLOCKED"
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/channels/backup":
			_ = json.NewEncoder(w).Encode(ChanBackupSnapshot{})
		default:
			t.Errorf("unexpected LND call %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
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
	fake := &fakeLND{password: "correct horse", state: "LOCKED", restartAfterUnlock: true}
	server := httptest.NewTLSServer(fake.handler(t))
	defer server.Close()

	dir := t.TempDir()
	certPath := filepath.Join(dir, "tls.cert")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	macPath := filepath.Join(dir, "admin.macaroon")
	if err := os.WriteFile(macPath, []byte("mac"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := New(ctx, server.URL, certPath, macPath, "correct horse", InitConfig{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if client == nil {
		t.Fatal("New() returned nil client")
	}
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
	fake := &fakeLND{password: "pw", state: "LOCKED"}
	server := httptest.NewTLSServer(fake.handler(t))
	defer server.Close()
	client := &Client{host: server.URL, httpClient: server.Client(), macaroon: "private", coreReadyURL: probe.URL + "/readyz"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := client.handleWalletState(ctx, "", "pw", InitConfig{}); !errors.Is(err, errCoreUnavailable) {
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
	if err := client.handleWalletState(ctx, "", "pw", InitConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := client.waitReadyReunlocking(ctx, "pw"); err != nil || fake.unlockCount() != 1 {
		t.Fatalf("recovery: unlocks=%d err=%v", fake.unlockCount(), err)
	}
	ready.Store(false)
	if err := client.handleWalletState(ctx, "", "pw", InitConfig{}); err != nil {
		t.Fatalf("an active wallet should remain accessible: %v", err)
	}
}

func TestWalletDoesNotGenerateSeedWhenCoreProbeUnreachable(t *testing.T) {
	probe := httptest.NewServer(http.NotFoundHandler())
	probe.Close()
	fake := &fakeLND{state: "NON_EXISTING"}
	server := httptest.NewTLSServer(fake.handler(t))
	defer server.Close()
	client := &Client{host: server.URL, httpClient: server.Client(), coreReadyURL: probe.URL + "/readyz"}
	if err := client.handleWalletState(t.Context(), "", "pw", InitConfig{}); !errors.Is(err, errCoreUnavailable) {
		t.Fatalf("wallet creation: %v", err)
	}
}

func TestWaitReadyReunlockingWrongPasswordFailsFast(t *testing.T) {
	fastReadyTiming(t)
	reunlockBaseBackoff = 0
	fake := &fakeLND{password: "right", state: "LOCKED"}
	server := httptest.NewTLSServer(fake.handler(t))
	defer server.Close()
	client := &Client{host: server.URL, httpClient: server.Client()}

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
	fake := &fakeLND{password: "pw", state: "LOCKED", unlockErr: "transient backend error"}
	server := httptest.NewTLSServer(fake.handler(t))
	defer server.Close()
	client := &Client{host: server.URL, httpClient: server.Client()}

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

func TestWaitReadyReunlockingNonExistingReturnsError(t *testing.T) {
	fastReadyTiming(t)
	fake := &fakeLND{state: "NON_EXISTING"}
	server := httptest.NewTLSServer(fake.handler(t))
	defer server.Close()
	client := &Client{host: server.URL, httpClient: server.Client()}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.waitReadyReunlocking(ctx, "pw"); !errors.Is(err, ErrLNDWalletMissing) {
		t.Fatalf("waitReadyReunlocking() error = %v, want ErrLNDWalletMissing", err)
	}
	if got := fake.unlockCount(); got != 0 {
		t.Fatalf("unlock calls = %d, want 0", got)
	}
}

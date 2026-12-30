package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"dexTakerController/internal/db"
)

func TestStartupProbesReflectReadiness(t *testing.T) {
	state := NewStartupState()
	server := NewServer(":0", nil).WithStartupState(state)

	live := httptest.NewRecorder()
	server.handleLivez(live, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if live.Code != http.StatusOK {
		t.Fatalf("livez status = %d, want 200", live.Code)
	}

	notReady := httptest.NewRecorder()
	server.handleReadyz(notReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if notReady.Code != http.StatusServiceUnavailable {
		t.Fatalf("initial readyz status = %d, want 503", notReady.Code)
	}
	legacyHealth := httptest.NewRecorder()
	server.handleHealth(legacyHealth, httptest.NewRequest(http.MethodGet, "/health", nil))
	if legacyHealth.Code != http.StatusServiceUnavailable {
		t.Fatalf("pre-database health status = %d, want 503", legacyHealth.Code)
	}

	state.SetDatabaseReady(true, "lnd_bootstrap", nil)
	stillPending := httptest.NewRecorder()
	server.handleReadyz(stillPending, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if stillPending.Code != http.StatusServiceUnavailable {
		t.Fatalf("database-only readyz status = %d, want 503", stillPending.Code)
	}

	state.SetLNDReady(true, "ready", nil)
	ready := httptest.NewRecorder()
	server.handleReadyz(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusOK {
		t.Fatalf("fully-ready readyz status = %d, want 200", ready.Code)
	}
}

func TestStartupGateBlocksRoutesUntilDatabaseReady(t *testing.T) {
	state := NewStartupState()
	server := NewServer(":0", nil).WithStartupState(state)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, path := range []string{"/api/transactions", "/api/lnd/wallet/state"} {
		rec := httptest.NewRecorder()
		server.startupGate(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s status = %d, want 503", path, rec.Code)
		}
	}
	state.SetDatabaseReady(true, "lnd_bootstrap", nil)
	unavailable := httptest.NewRecorder()
	server.startupGate(http.HandlerFunc(server.handleStats)).ServeHTTP(unavailable, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
	if unavailable.Code != http.StatusServiceUnavailable {
		t.Fatalf("stats without repository = %d, want 503", unavailable.Code)
	}
	server.WithRepository(&db.TransactionRepository{})
	rec := httptest.NewRecorder()
	server.startupGate(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/lnd/wallet/state", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("LND route status after database readiness = %d, want 204", rec.Code)
	}
}

func TestStartupStateConcurrentUpdates(t *testing.T) {
	state := NewStartupState()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			state.SetDatabaseReady(i%2 == 0, "database", errors.New("temporary database failure"))
			state.SetLNDReady(i%3 == 0, "lnd", nil)
			_ = state.Snapshot()
		}(i)
	}
	wg.Wait()
	if state.Snapshot().Phase == "" {
		t.Fatal("phase must always be populated")
	}
}

func TestReadyzRejectsLockedOrUnreachableLND(t *testing.T) {
	state := NewStartupState()
	state.SetDatabaseReady(true, "lnd_bootstrap", nil)
	state.SetLNDReady(true, "ready", nil)

	var (
		probeState string
		probeErr   error
	)
	server := NewServer(":0", nil).
		WithStartupState(state).
		WithLNDManagement(LNDManagement{
			StateProbe: func(context.Context) (string, error) {
				return probeState, probeErr
			},
		})

	t.Run("locked wallet returns 503", func(t *testing.T) {
		probeState, probeErr = "LOCKED", nil
		rec := httptest.NewRecorder()
		server.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		var snap StartupSnapshot
		if err := json.NewDecoder(rec.Body).Decode(&snap); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if snap.LNDReady {
			t.Fatalf("lnd_ready = true, want false")
		}
		if snap.Phase != "lnd_locked" {
			t.Fatalf("phase = %q, want lnd_locked", snap.Phase)
		}
		if snap.LastError != "LND wallet state is LOCKED" {
			t.Fatalf("last_error = %q, want %q", snap.LastError, "LND wallet state is LOCKED")
		}
	})

	t.Run("probe error returns 503", func(t *testing.T) {
		probeState, probeErr = "", errors.New("dial tcp 127.0.0.1:8080: connection refused")
		rec := httptest.NewRecorder()
		server.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		var snap StartupSnapshot
		if err := json.NewDecoder(rec.Body).Decode(&snap); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if snap.LNDReady || snap.Phase != "lnd_unavailable" {
			t.Fatalf("snapshot = %+v, want lnd_ready=false phase=lnd_unavailable", snap)
		}
	})

	t.Run("recovers to 200 when wallet becomes RPC_ACTIVE or SERVER_ACTIVE", func(t *testing.T) {
		for _, active := range []string{"RPC_ACTIVE", "SERVER_ACTIVE"} {
			probeState, probeErr = active, nil
			rec := httptest.NewRecorder()
			server.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("state %s: status = %d, want 200", active, rec.Code)
			}
			var snap StartupSnapshot
			if err := json.NewDecoder(rec.Body).Decode(&snap); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if !snap.LNDReady || !snap.DatabaseReady {
				t.Fatalf("state %s: snapshot = %+v, want ready", active, snap)
			}
		}
	})
}

func TestWriteErrorRedactsSecrets(t *testing.T) {
	rec := httptest.NewRecorder()
	rawErr := errors.New(`Post "https://api.telegram.org/bot999:SECRET_TOK/sendMessage?aezeed_passphrase=mysecret": Bearer topsecret`)
	writeError(rec, http.StatusInternalServerError, rawErr)
	var body struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	combined := body.Error + " " + body.Detail
	for _, secret := range []string{"999:SECRET_TOK", "mysecret", "topsecret"} {
		if strings.Contains(combined, secret) {
			t.Fatalf("writeError leaked secret %q in response: %+v", secret, body)
		}
	}
	if !strings.Contains(body.Error, "/bot<REDACTED>") || !strings.Contains(body.Error, "aezeed_passphrase=<REDACTED>") || !strings.Contains(body.Error, "Bearer <REDACTED>") {
		t.Fatalf("expected redaction markers in response: %+v", body)
	}
}

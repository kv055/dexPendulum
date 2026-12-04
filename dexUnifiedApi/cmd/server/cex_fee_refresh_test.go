package main

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"commons/credentialcrypto"
	"commons/exchangecredentials"
	"commons/mmcapabilities"
	"dexunifiedapi/internal/testdb"
)

func TestPeriodicCEXFeeRefreshRepeatsAndReportsFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		runPeriodicCEXFeeRefresh(ctx, time.Millisecond, func(context.Context) error {
			calls.Add(1)
			return errors.New("refresh failed")
		}, func(error) {
			if calls.Load() >= 2 {
				cancel()
			}
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("periodic fee refresh did not repeat")
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("refresh calls = %d, want at least 2", got)
	}
}

// Kraken keeps spot and futures permissions on separate keys. The hedge fee
// refresh must try the futures key first even when the spot key was updated
// more recently, or every refresh logs the spot key's authenticationError.
func TestHedgeFeeCredentialsPreferHedgeCapableKey(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	database := testdb.Open(t)
	ctx := context.Background()

	var accountID int64
	if err := database.QueryRowContext(ctx, `INSERT INTO accounts (provider, category) VALUES ('Kraken', 'CEX') RETURNING id`).Scan(&accountID); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	insertKey := func(apiKey, permissions string, updatedAt time.Time) {
		t.Helper()
		encryptedKey, err := credentialcrypto.Encrypt(apiKey)
		if err != nil {
			t.Fatalf("encrypt key: %v", err)
		}
		encryptedSecret, err := credentialcrypto.Encrypt(apiKey + "-secret")
		if err != nil {
			t.Fatalf("encrypt secret: %v", err)
		}
		if _, err := database.ExecContext(ctx, `INSERT INTO api_keys (account_id, name, api_key, api_secret, is_active, permissions, updated_at)
			VALUES ($1, $2, $3, $4, TRUE, $5::jsonb, $6)`, accountID, apiKey, encryptedKey, encryptedSecret, permissions, updatedAt); err != nil {
			t.Fatalf("insert key %s: %v", apiKey, err)
		}
	}
	now := time.Now().UTC()
	insertKey("futures-key", `{"hedge_positions": "granted", "spot_trading": "denied"}`, now.Add(-time.Minute))
	insertKey("spot-key", `{"hedge_positions": "denied", "spot_trading": "granted"}`, now)

	store := exchangecredentials.NewStore(database.DB)
	newestFirst, err := store.ResolveAll("kraken")
	if err != nil {
		t.Fatalf("ResolveAll: %v", err)
	}
	if got := keyOrder(newestFirst); got != "spot-key,futures-key" {
		t.Fatalf("ResolveAll order = %s, want newest first", got)
	}
	hedgeFirst, err := store.ResolveAllPreferring("kraken", mmcapabilities.PermHedgePositions)
	if err != nil {
		t.Fatalf("ResolveAllPreferring: %v", err)
	}
	if got := keyOrder(hedgeFirst); got != "futures-key,spot-key" {
		t.Fatalf("ResolveAllPreferring order = %s, want the hedge-capable key first", got)
	}
}

func keyOrder(sets []exchangecredentials.Credentials) string {
	keys := make([]string, 0, len(sets))
	for _, set := range sets {
		keys = append(keys, set.APIKey)
	}
	return strings.Join(keys, ",")
}

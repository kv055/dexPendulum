package cexaccount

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

type mutableCredRepo struct {
	mu   sync.Mutex
	keys map[string][]db.APIKey
}

func (r *mutableCredRepo) GetActiveAPIKeysForProvider(_ context.Context, provider string) ([]db.APIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	src := r.keys[provider]
	out := make([]db.APIKey, len(src))
	copy(out, src)
	return out, nil
}

func (r *mutableCredRepo) GetTransactionsByCEX(string) ([]db.Transaction, error) {
	return nil, nil
}

func TestHedgeAccountIdentityPinningPreventsWrongAccountSettlement(t *testing.T) {
	// Simulate two underlying Binance accounts:
	// - keyA1 and keyA2 both belong to Binance UID 1001 (holds a -0.01 BTC short).
	// - keyB belongs to Binance UID 2002 (completely flat).
	var mu sync.Mutex
	shortOnA := -0.01
	closeHits := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-MBX-APIKEY")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v3/account":
			uid := int64(1001)
			if key == "key-acct-b" {
				uid = 2002
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uid": uid, "canTrade": true, "canWithdraw": true, "canDeposit": true,
			})
		case r.URL.Path == "/fapi/v3/positionRisk":
			mu.Lock()
			amt := "0"
			if key == "key-acct-a-1" || key == "key-acct-a-2" {
				if shortOnA != 0 {
					amt = "-0.01"
				}
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"symbol": "BTCUSDT", "positionAmt": amt, "entryPrice": "65000", "unRealizedProfit": "0"},
			})
		case r.URL.Path == "/fapi/v1/order" && r.Method == http.MethodPost:
			mu.Lock()
			closeHits[key]++
			if key == "key-acct-a-1" || key == "key-acct-a-2" {
				shortOnA = 0
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orderId": 9001, "symbol": "BTCUSDT", "status": "FILLED",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	perms := json.RawMessage(`{"hedge_positions":"granted"}`)
	keyA1 := db.APIKey{ID: 10, Name: "A1", APIKey: "key-acct-a-1", APISecret: "sec-a1", IsActive: true, Permissions: perms}
	keyA2 := db.APIKey{ID: 11, Name: "A2-rotated", APIKey: "key-acct-a-2", APISecret: "sec-a2", IsActive: true, Permissions: perms}
	keyB := db.APIKey{ID: 20, Name: "B", APIKey: "key-acct-b", APISecret: "sec-b", IsActive: true, Permissions: perms}

	repo := &mutableCredRepo{keys: map[string][]db.APIKey{"Binance": {keyA1, keyB}}}
	svc := NewService(repo, Config{BinanceBaseURL: srv.URL, BinanceFuturesBaseURL: srv.URL})
	ctx := context.Background()

	// 1. Pin account identity while keyA1 is preferred.
	pinned, err := svc.ResolveHedgeAccount(ctx, "binance_futures")
	if err != nil {
		t.Fatalf("ResolveHedgeAccount: %v", err)
	}
	if pinned.APIKeyID != 10 || pinned.AccountID != "binance:1001" || pinned.KeyFingerprint == "" {
		t.Fatalf("unexpected pinned identity: %+v", pinned)
	}

	// 2. Flip preferred key order so Account B (flat!) is first in DB.
	repo.mu.Lock()
	repo.keys["Binance"] = []db.APIKey{keyB, keyA1}
	repo.mu.Unlock()

	// Pinned live position check MUST still inspect Account A (short 0.01), NOT flat Account B!
	snap, err := svc.LiveHedgePositionForAccount(ctx, "binance_futures", "BTCUSDT", pinned)
	if err != nil {
		t.Fatalf("LiveHedgePositionForAccount with flipped order: %v", err)
	}
	if snap.Side != "short" || snap.SizeBTC != 0.01 {
		t.Fatalf("read wrong account: %+v, want short 0.01 on Account A", snap)
	}

	// Unpinned query when two accounts exist MUST fail closed instead of guessing Account B.
	if _, err := svc.LiveHedgePositionForAccount(ctx, "binance_futures", "BTCUSDT", nil); !errors.Is(err, ErrHedgeAccountIdentityMismatch) {
		t.Fatalf("expected ErrHedgeAccountIdentityMismatch for unpinned multi-account lookup, got %v", err)
	}

	// 3. Remove keyA1 completely leaving ONLY Account B -> MUST fail closed!
	repo.mu.Lock()
	repo.keys["Binance"] = []db.APIKey{keyB}
	repo.mu.Unlock()

	if _, err := svc.LiveHedgePositionForAccount(ctx, "binance_futures", "BTCUSDT", pinned); !errors.Is(err, ErrHedgeAccountIdentityMismatch) {
		t.Fatalf("expected ErrHedgeAccountIdentityMismatch when only Account B active, got %v", err)
	}
	if _, err := svc.CloseHedgeForAccount(ctx, "binance_futures", "BTCUSDT", "long", 0.01, "tf-1-c1", pinned); !errors.Is(err, ErrHedgeAccountIdentityMismatch) {
		t.Fatalf("expected ErrHedgeAccountIdentityMismatch on close when only Account B active, got %v", err)
	}

	// 4. Add rotated keyA2 (same underlying UID 1001) alongside Account B -> allowed and closes on Account A!
	repo.mu.Lock()
	repo.keys["Binance"] = []db.APIKey{keyB, keyA2}
	repo.mu.Unlock()

	closeRes, err := svc.CloseHedgeForAccount(ctx, "binance_futures", "BTCUSDT", "long", 0.01, "tf-1-c2", pinned)
	if err != nil {
		t.Fatalf("CloseHedgeForAccount with verified same-account replacement key: %v", err)
	}
	if closeRes.Account == nil || closeRes.Account.APIKeyID != 11 || closeRes.Account.AccountID != "binance:1001" {
		t.Fatalf("unexpected close account proof: %+v", closeRes.Account)
	}
	mu.Lock()
	defer mu.Unlock()
	if closeHits["key-acct-b"] != 0 || closeHits["key-acct-a-2"] != 1 {
		t.Fatalf("closeHits = %+v, want key-acct-a-2=1 and key-acct-b=0", closeHits)
	}
}

func TestHedgeAccountPinningBlocksInPlaceKeyOverwriteWithoutAccountID(t *testing.T) {
	// Simulate a Binance futures-only key (no spot UID returned) whose row ID=10
	// is overwritten in place with a different key string.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/fapi/v3/positionRisk") {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"symbol": "BTCUSDT", "positionAmt": "0", "entryPrice": "0", "unRealizedProfit": "0"},
			})
			return
		}
		http.Error(w, "spot denied", http.StatusForbidden)
	}))
	defer srv.Close()

	perms := json.RawMessage(`{"hedge_positions":"granted"}`)
	repo := &mutableCredRepo{keys: map[string][]db.APIKey{
		"Binance": {{ID: 10, Name: "FutOnly", APIKey: "orig-key", APISecret: "sec", IsActive: true, Permissions: perms}},
	}}
	svc := NewService(repo, Config{BinanceBaseURL: srv.URL, BinanceFuturesBaseURL: srv.URL})
	ctx := context.Background()

	pinned, err := svc.ResolveHedgeAccount(ctx, "binance_futures")
	if err != nil {
		t.Fatalf("ResolveHedgeAccount: %v", err)
	}
	if pinned.APIKeyID != 10 || pinned.AccountID != "" || pinned.KeyFingerprint == "" {
		t.Fatalf("unexpected pinned identity: %+v", pinned)
	}

	// Overwrite APIKey on row ID=10 with a different key -> fingerprint mismatch must fail closed.
	repo.mu.Lock()
	repo.keys["Binance"][0].APIKey = "different-account-key"
	repo.mu.Unlock()

	if _, err := svc.LiveHedgePositionForAccount(ctx, "binance_futures", "BTCUSDT", pinned); !errors.Is(err, ErrHedgeAccountIdentityMismatch) {
		t.Fatalf("expected ErrHedgeAccountIdentityMismatch after in-place key overwrite, got %v", err)
	}
}

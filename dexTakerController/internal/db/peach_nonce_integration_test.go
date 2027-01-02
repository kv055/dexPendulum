package db

import (
	"errors"
	"os"
	"sync"
	"testing"

	"commons/peach"
	"dexTakerController/internal/testdb"

	"gorm.io/gorm"
)

func peachNonceDB(t *testing.T) *gorm.DB {
	t.Helper()
	database := testdb.Open(t)
	raw, err := os.ReadFile("../../../dexUnifiedApi/db/migrations/20261230193000_peach_nonce_claims.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(string(raw)).Error; err != nil {
		t.Fatal(err)
	}
	return database
}

func TestPeachNonceClaimSurvivesRestart(t *testing.T) {
	database := peachNonceDB(t)
	session := peach.NonceSession{SellerPublicNonce: "seller", BuyerPublicNonce: "buyer", MsgHex: "message"}
	if err := NewPeachNonceGuard(database).ClaimNonceSession(session); err != nil {
		t.Fatal(err)
	}
	// A new guard has no memory of its own, like a restarted process.
	restarted := NewPeachNonceGuard(database)
	if err := restarted.ClaimNonceSession(session); err != nil {
		t.Fatalf("retry of the same session: %v", err)
	}
	for name, reuse := range map[string]peach.NonceSession{
		"other message":     {SellerPublicNonce: "seller", BuyerPublicNonce: "buyer", MsgHex: "changed"},
		"other buyer nonce": {SellerPublicNonce: "seller", BuyerPublicNonce: "changed", MsgHex: "message"},
	} {
		if err := restarted.ClaimNonceSession(reuse); !errors.Is(err, peach.ErrNonceAlreadyUsed) || errors.Is(err, peach.ErrNonceClaimUnavailable) {
			t.Fatalf("%s: err=%v, want ErrNonceAlreadyUsed", name, err)
		}
	}
	if err := restarted.ClaimNonceSession(session); err != nil {
		t.Fatalf("refused reuse changed the first claim: %v", err)
	}
}

func TestPeachNonceClaimHasOneWinner(t *testing.T) {
	database := peachNonceDB(t)
	const workers = 8
	results := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			results[i] = NewPeachNonceGuard(database).ClaimNonceSession(peach.NonceSession{
				SellerPublicNonce: "seller", BuyerPublicNonce: "buyer", MsgHex: string(rune('a' + i)),
			})
		})
	}
	close(start)
	wg.Wait()
	winners := 0
	for i, err := range results {
		switch {
		case err == nil:
			winners++
		case !errors.Is(err, peach.ErrNonceAlreadyUsed):
			t.Errorf("worker %d: %v", i, err)
		}
	}
	if winners != 1 {
		t.Fatalf("%d sessions may sign with the same nonce, want 1", winners)
	}
}

func TestPeachNonceClaimFailsWithoutStorage(t *testing.T) {
	database := peachNonceDB(t)
	if err := database.Exec("DROP TABLE peach_nonce_claims").Error; err != nil {
		t.Fatal(err)
	}
	session := peach.NonceSession{SellerPublicNonce: "seller", BuyerPublicNonce: "buyer", MsgHex: "message"}
	for name, guard := range map[string]*PeachNonceGuard{"no table": NewPeachNonceGuard(database), "no database": NewPeachNonceGuard(nil), "no guard": nil} {
		if err := guard.ClaimNonceSession(session); !errors.Is(err, peach.ErrNonceClaimUnavailable) {
			t.Errorf("%s: err=%v, want ErrNonceClaimUnavailable", name, err)
		}
	}
	if err := NewPeachNonceGuard(database).ClaimNonceSession(peach.NonceSession{SellerPublicNonce: "seller"}); err == nil {
		t.Error("claimed an incomplete session")
	}
}

package dexaccount

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
)

func TestHodlContractMustMatchApprovedSale(t *testing.T) {
	in := OfferInput{OfferID: "offer", BTCAmount: .001, FiatAmount: 100, FiatCurrency: "EUR"}
	c := hodlhodl.Contract{ID: "receipt", OfferID: "offer", YourRole: "seller", Status: hodlhodl.ContractPending, AssetCode: "BTC", CurrencyCode: "EUR", Volume: "0.00100000", Value: "100.00"}
	c.Escrow.Address = "escrow"
	if err := validateHodlContract(in, &c); err != nil {
		t.Fatal(err)
	}
	// Tiny rounding/floating-price jitter within 25 bps (and pending empty escrow address) is accepted.
	withinTol := c
	withinTol.Volume = "0.00100100" // +10 bps
	withinTol.Escrow.Address = ""
	if err := validateHodlContract(in, &withinTol); err != nil {
		t.Fatalf("valid contract within slippage tolerance rejected: %v", err)
	}
	for _, change := range []func(*hodlhodl.Contract){
		func(c *hodlhodl.Contract) { c.Volume = "0.00100500" }, // +50 bps unfavorable
		func(c *hodlhodl.Contract) { c.Value = "99.90" },
		func(c *hodlhodl.Contract) { c.YourRole = "buyer" },
		func(c *hodlhodl.Contract) { c.CurrencyCode = "USD" },
		func(c *hodlhodl.Contract) { c.OfferID = "other" },
		func(c *hodlhodl.Contract) { c.Status = hodlhodl.ContractCanceled },
		func(c *hodlhodl.Contract) { c.ID = "" },
	} {
		got := c
		change(&got)
		if validateHodlContract(in, &got) == nil {
			t.Fatalf("accepted changed contract: %+v", got)
		}
	}
}

func TestHodlHodlCreateContractOmitsEmptyVolumeAndFetchCounterpartyAndPrePaidRetry(t *testing.T) {
	var seenCreateBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/contracts":
			_ = json.NewDecoder(r.Body).Decode(&seenCreateBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"contract": map[string]any{
					"id": "hh-1", "status": "pending", "your_role": "seller",
					"offer_id": "offer-1", "value": "100.00", "volume": "0.00100000",
					"currency_code": "EUR", "asset_code": "BTC",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/contracts/hh-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"contract": map[string]any{
					"id": "hh-1", "status": "in_progress", "your_role": "seller",
					"offer_id": "offer-1", "value": "100.00", "volume": "0.00100000",
					"currency_code": "EUR", "asset_code": "BTC",
					"counterparty": map[string]any{"login": "alice", "rating": "1.0", "trades_count": 12},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := hodlhodl.NewClient(srv.URL, "key").WithSignatureKey("sig")
	if _, err := client.CreateContract(context.Background(), hodlhodl.CreateContractParams{
		OfferID: "offer-1", OfferVersion: "v1", PaymentMethodInstructionID: "pmi-1", PaymentMethodInstructionVer: "v1",
		Value: "100.00",
	}); err != nil {
		t.Fatalf("CreateContract: %v", err)
	}
	contractObj, _ := seenCreateBody["contract"].(map[string]any)
	if _, hasVolume := contractObj["volume"]; hasVolume {
		t.Fatalf("CreateContract sent empty mutually-exclusive volume key: %+v", contractObj)
	}

	// FetchCounterparty must call HodlHodl (not fetchBisq!).
	resolver := NewPaymentResolver(nil, nil, nil, nil, client)
	cpRaw, err := resolver.FetchCounterparty(context.Background(), "hodlhodl", map[string]any{"contract_id": "hh-1"})
	if err != nil {
		t.Fatalf("FetchCounterparty(hodlhodl) failed: %v", err)
	}
	if !strings.Contains(string(cpRaw), `"login":"alice"`) {
		t.Fatalf("unexpected counterparty payload: %s", cpRaw)
	}

	// releaseHodlHodl before buyer clicks paid returns retryable ErrHodlHodlAwaitingBuyerPaid.
	releaser := NewReleaser(nil, nil, client, nil, HodlHodlEscrowConfig{EncryptedSeed: "ES1:dummy", PaymentPassword: "pw"})
	if _, err := releaser.Release(context.Background(), ReleaseInput{Exchange: "hodlhodl", ContractID: "hh-1"}); !errors.Is(err, ErrHodlHodlAwaitingBuyerPaid) {
		t.Fatalf("Release before paid err = %v, want ErrHodlHodlAwaitingBuyerPaid", err)
	}
}

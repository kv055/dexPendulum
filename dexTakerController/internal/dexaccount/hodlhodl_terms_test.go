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
	// A favorable move and a pending empty address are valid before funding.
	withinTol := c
	withinTol.Volume = "0.00099900"
	withinTol.Escrow.Address = ""
	if err := validateHodlContract(in, &withinTol); err != nil {
		t.Fatalf("valid contract within slippage tolerance rejected: %v", err)
	}
	for _, change := range []func(*hodlhodl.Contract){
		func(c *hodlhodl.Contract) { c.Volume = "0.00100001" },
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

func TestAuditHodlConfirmation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/contracts/hh-1" {
			_, _ = w.Write([]byte(`{"status":"success","contract":{"id":"hh-1","status":"pending","your_role":"seller","offer_id":"offer-1","value":"100.00","volume":"0.00100000","currency_code":"EUR","asset_code":"BTC","escrow":{"address":"bc1qfixture"}}}`))
			return
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	tk := &Taker{hodlhodl: hodlhodl.NewClient(srv.URL, "key")}
	receipt := map[string]any{"contract_id": "hh-1", "offer_id": "offer-1", "hodl_sale": OfferInput{OfferID: "offer-1", BTCAmount: .001, FiatAmount: 100, FiatCurrency: "EUR"}}
	addr, _, err := tk.pollHodlHodlDeposit(t.Context(), receipt)
	if err == nil && addr != "" {
		t.Fatalf("confirmation unavailable, returned funding address for status=%s", receipt["status"])
	}
}

func TestHodlLostConfirmationRequiresMatchingDeposit(t *testing.T) {
	for _, scenario := range []string{"confirmed", "wrong id", "changed address", "changed price", "pending", "no script yet", "foreign escrow", "no escrow secrets"} {
		t.Run(scenario, func(t *testing.T) {
			in := OfferInput{OfferID: "offer", BTCAmount: .001, FiatAmount: 100, FiatCurrency: "EUR"}
			pending := hodlhodl.Contract{ID: "receipt", OfferID: "offer", YourRole: "seller", Status: hodlhodl.ContractPending, AssetCode: "BTC", CurrencyCode: "EUR", Volume: "0.00100000", Value: "100.00"}
			secrets, script, address := testHodlEscrow(t, 7)
			pending.Escrow.Address, pending.Escrow.WitnessScript, pending.Escrow.Index = address, script, 7
			final := pending
			final.Status = hodlhodl.ContractDepositing
			switch scenario {
			case "wrong id":
				final.ID = "other"
			case "changed address":
				final.Escrow.Address = "other"
			case "no script yet":
				final.Escrow.WitnessScript = ""
			case "foreign escrow":
				// A valid escrow of ours, but not for this contract's key.
				_, final.Escrow.WitnessScript, final.Escrow.Address = testHodlEscrow(t, 8)
				pending.Escrow = final.Escrow
			case "no escrow secrets":
				secrets = HodlHodlEscrowConfig{}
			case "changed price":
				final.Value = "99"
			case "pending":
				final.Status = hodlhodl.ContractPending
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/contracts/receipt" {
					_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "contract": final})
					return
				}
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}))
			defer srv.Close()
			tk := (&Taker{hodlhodl: hodlhodl.NewClient(srv.URL, "key")}).WithHodlHodlEscrow(secrets)
			got, err := tk.fundableHodlContract(t.Context(), in, pending.ID, &pending)
			if (err == nil) != (scenario == "confirmed") || (got != nil) != (err == nil) {
				t.Fatalf("contract=%v error=%v", got, err)
			}
			if errors.Is(err, ErrDepositPending) != (scenario == "no script yet") {
				t.Fatalf("error=%v, only a missing script is worth waiting for", err)
			}
		})
	}
}

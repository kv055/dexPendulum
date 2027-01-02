package dexaccount

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	for _, scenario := range []string{"confirmed", "wrong id", "changed address", "changed price", "pending", "refused", "lookup down", "no script yet", "foreign escrow", "no escrow secrets"} {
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
			case "pending", "refused":
				final.Status = hodlhodl.ContractPending
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario == "refused" && r.Method == http.MethodPost {
					http.Error(w, `{"status":"error","error_code":"validation"}`, http.StatusUnprocessableEntity)
					return
				}
				if scenario != "lookup down" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/contracts/receipt" {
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
			waits := scenario == "no script yet" || scenario == "pending" || scenario == "lookup down"
			if errors.Is(err, ErrDepositPending) != waits {
				t.Fatalf("error=%v, want waiting=%v", err, waits)
			}
		})
	}
}

// hodlSale returns a pending sale of ours and what we saved when we took it.
func hodlSale(t *testing.T) (hodlhodl.Contract, map[string]any, HodlHodlEscrowConfig) {
	t.Helper()
	secrets, script, address := testHodlEscrow(t, 7)
	c := hodlhodl.Contract{ID: "c1", OfferID: "o1", YourRole: "seller", Status: hodlhodl.ContractPending, AssetCode: "BTC", CurrencyCode: "EUR", Volume: "0.00100000", Value: "100.00"}
	c.Escrow.Address, c.Escrow.WitnessScript, c.Escrow.Index = address, script, 7
	return c, map[string]any{
		"contract_id": "c1", "offer_id": "o1", "taken_at": time.Now().UTC().Format(time.RFC3339),
		"hodl_sale": OfferInput{OfferID: "o1", BTCAmount: .001, FiatAmount: 100, FiatCurrency: "EUR"},
	}, secrets
}

// The normal course of a HodlHodl sale: the buyer confirms some minutes after us.
// We must confirm exactly once, survive an outage and fund only after the buyer.
func TestHodlDepositWaitsForTheBuyer(t *testing.T) {
	contract, execution, secrets := hodlSale(t)
	address := contract.Escrow.Address
	contract.Escrow.Address = ""
	confirms, down := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/contracts/c1/confirm" {
			confirms++
			contract.Escrow.YouConfirmed = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "contract": contract})
	}))
	defer srv.Close()
	tk := (&Taker{hodlhodl: hodlhodl.NewClient(srv.URL, "key")}).WithHodlHodlEscrow(secrets)

	for _, step := range []struct {
		name     string
		change   func()
		confirms int
		funded   bool
	}{
		{"no escrow address yet", func() {}, 0, false},
		{"we confirm", func() { contract.Escrow.Address = address }, 1, false},
		{"buyer still missing", func() {}, 1, false},
		{"HodlHodl down", func() { down = true }, 1, false},
		{"buyer confirmed", func() { down = false; contract.Status = hodlhodl.ContractDepositing }, 1, true},
	} {
		step.change()
		tk.hodlReads = nil // a minute has passed
		got, _, err := tk.ResolveDeposit(t.Context(), "hodlhodl", execution)
		if confirms != step.confirms {
			t.Fatalf("%s: confirmed %d times, want %d", step.name, confirms, step.confirms)
		}
		if step.funded && (err != nil || got != address || execution["escrow_address"] != address) {
			t.Fatalf("%s: address=%q err=%v", step.name, got, err)
		}
		if !step.funded && (got != "" || !errors.Is(err, ErrDepositPending)) {
			t.Fatalf("%s: address=%q err=%v, want to keep waiting", step.name, got, err)
		}
	}
}

func TestHodlDepositStopsWaiting(t *testing.T) {
	for name, tc := range map[string]struct {
		takenAt any
		change  func(*hodlhodl.Contract)
		waits   bool
	}{
		"inside the window": {time.Now().UTC().Add(-9 * time.Minute).Format(time.RFC3339), func(*hodlhodl.Contract) {}, true},
		"window over":       {time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339), func(*hodlhodl.Contract) {}, false},
		"start unknown":     {nil, func(*hodlhodl.Contract) {}, false},
		"wrong contract":    {time.Now().UTC().Format(time.RFC3339), func(c *hodlhodl.Contract) { c.ID = "other" }, false},
		"buyer canceled":    {time.Now().UTC().Format(time.RFC3339), func(c *hodlhodl.Contract) { c.Status = hodlhodl.ContractCanceled }, false},
	} {
		t.Run(name, func(t *testing.T) {
			contract, execution, secrets := hodlSale(t)
			contract.Escrow.YouConfirmed = true
			execution["taken_at"] = tc.takenAt
			tc.change(&contract)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "contract": contract})
			}))
			defer srv.Close()
			tk := (&Taker{hodlhodl: hodlhodl.NewClient(srv.URL, "key")}).WithHodlHodlEscrow(secrets)
			address, _, err := tk.ResolveDeposit(t.Context(), "hodlhodl", execution)
			if address != "" || err == nil || errors.Is(err, ErrDepositPending) != tc.waits {
				t.Fatalf("address=%q err=%v, want waiting=%v", address, err, tc.waits)
			}
			if !tc.waits && !strings.Contains(err.Error(), "c1") && name != "buyer canceled" {
				t.Fatalf("err=%v does not name the contract", err)
			}
		})
	}
}

// HodlHodl limits callers that look a contract up more than about once a minute.
// The relay worker passes twice a minute.
func TestHodlDepositAsksOnceAMinute(t *testing.T) {
	contract, execution, secrets := hodlSale(t)
	contract.Escrow.YouConfirmed = true
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "contract": contract})
	}))
	defer srv.Close()
	tk := (&Taker{hodlhodl: hodlhodl.NewClient(srv.URL, "key")}).WithHodlHodlEscrow(secrets)
	for _, tc := range []struct {
		ago  time.Duration
		want int
	}{{0, 1}, {0, 1}, {30 * time.Second, 1}, {DepositRecheckInterval, 2}} {
		for id, at := range tk.hodlReads {
			tk.hodlReads[id] = at.Add(-tc.ago)
		}
		if _, _, err := tk.ResolveDeposit(t.Context(), "hodlhodl", execution); !errors.Is(err, ErrDepositPending) || requests != tc.want {
			t.Fatalf("after %s: requests=%d want %d, err=%v", tc.ago, requests, tc.want, err)
		}
	}
}

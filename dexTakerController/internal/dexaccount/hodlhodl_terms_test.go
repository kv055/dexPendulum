package dexaccount

import (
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
	for _, change := range []func(*hodlhodl.Contract){
		func(c *hodlhodl.Contract) { c.Volume = "0.00100001" },
		func(c *hodlhodl.Contract) { c.Value = "99.99" },
		func(c *hodlhodl.Contract) { c.YourRole = "buyer" },
		func(c *hodlhodl.Contract) { c.CurrencyCode = "USD" },
		func(c *hodlhodl.Contract) { c.OfferID = "other" },
		func(c *hodlhodl.Contract) { c.Status = hodlhodl.ContractCanceled },
		func(c *hodlhodl.Contract) { c.Escrow.Address = "" },
	} {
		got := c
		change(&got)
		if validateHodlContract(in, &got) == nil {
			t.Fatalf("accepted changed contract: %+v", got)
		}
	}
}

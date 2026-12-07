package main

import (
	"strings"
	"testing"
)

func limitOffer(denomination string, btcMin, btcMax, fiatMin, fiatMax float64) *LiveOffer {
	return &LiveOffer{
		FiatCurrency:       "EUR",
		VolumeDenomination: denomination,
		BTCMin:             &btcMin,
		BTCMax:             &btcMax,
		FiatMin:            &fiatMin,
		FiatMax:            &fiatMax,
	}
}

// Prod case (Bisq offer 763399): the maker fixed 0.01–0.02 BTC; the snapshot
// stored fiat_max as the truncated 878 although 0.02 BTC is 878.46 EUR.
func TestBTCDenominatedFullSizeIgnoresTruncatedFiatMax(t *testing.T) {
	o := limitOffer("BTC", 0.01, 0.02, 439, 878)
	got, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.02, Fiat: 878.46}, 43923)
	if reason != "" {
		t.Fatalf("full BTC size rejected: %s", reason)
	}
	if got.BTC != 0.02 || got.Fiat != 878.46 {
		t.Fatalf("size changed: %+v", got)
	}
}

// Prod case (Peach): a fixed-amount offer whose stored fiat_max (882) is below
// its own size at its own fixed price (882.47 EUR).
func TestBTCDenominatedFixedAmountOfferIsQuotable(t *testing.T) {
	o := limitOffer("BTC", 0.00182083, 0.00182083, 882, 882)
	if _, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.00182083, Fiat: 882.47}, 484655); reason != "" {
		t.Fatalf("fixed-amount offer rejected at its only size: %s", reason)
	}
}

func TestBTCDenominatedStillEnforcesBTCLimits(t *testing.T) {
	o := limitOffer("BTC", 0.01, 0.02, 439, 878)
	if _, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.0201, Fiat: 882.85}, 43923); !strings.Contains(reason, "above this offer's maximum of 0.02 BTC") {
		t.Fatalf("over-max BTC accepted or wrong reason: %q", reason)
	}
	if _, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.0099, Fiat: 434.84}, 43923); !strings.Contains(reason, "below this offer's minimum of 0.01 BTC") {
		t.Fatalf("under-min BTC accepted or wrong reason: %q", reason)
	}
}

// Typing the max in fiat rounds to a BTC size one sat over the maker's max;
// it is snapped onto the max and the fiat recomputed at the offer price.
func TestBTCDenominatedSnapsOneSatOverToMax(t *testing.T) {
	o := limitOffer("BTC", 0.01, 0.02, 439, 878)
	got, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.02000001, Fiat: 878.46}, 43923)
	if reason != "" {
		t.Fatalf("one sat over rejected: %s", reason)
	}
	if got.BTC != 0.02 || got.Fiat != 878.46 {
		t.Fatalf("want snapped to 0.02 BTC / 878.46 EUR, got %+v", got)
	}
}

// A fiat-denominated offer is bound by its fiat limits; its BTC limits are the
// conversion at the snapshot price and go stale when the price moves.
func TestFiatDenominatedIgnoresStaleBTCLimits(t *testing.T) {
	o := limitOffer("EUR", 0.002, 0.01, 100, 500)
	// Price fell since the snapshot: 500 EUR is now more than 0.01 BTC.
	if _, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.01020408, Fiat: 500}, 49000); reason != "" {
		t.Fatalf("max fiat size rejected by stale BTC limit: %s", reason)
	}
	if _, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.0103, Fiat: 504.70}, 49000); !strings.Contains(reason, "above this offer's maximum of 500 EUR") {
		t.Fatalf("over-max fiat accepted or wrong reason: %q", reason)
	}
}

func TestFiatDenominatedSnapsOneCentOverToMax(t *testing.T) {
	o := limitOffer("EUR", 0.002, 0.01, 100, 500)
	got, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.01, Fiat: 500.01}, 50001)
	if reason != "" {
		t.Fatalf("one cent over rejected: %s", reason)
	}
	if got.Fiat != 500 || got.BTC != 0.00999980 {
		t.Fatalf("want snapped to 500 EUR / 0.0099998 BTC, got %+v", got)
	}
}

// Offers persisted before volume_denomination was recorded keep the old check
// of both units.
func TestLegacyOfferWithoutDenominationChecksBothUnits(t *testing.T) {
	o := limitOffer("", 0.01, 0.02, 439, 878)
	if _, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 0.02, Fiat: 878.46}, 43923); !strings.Contains(reason, "above this offer's maximum of 878 EUR") {
		t.Fatalf("legacy offer: want fiat max enforced, got %q", reason)
	}
}

// With exact fiat limits a fiat-denominated offer's full size passes: a Hodl
// Hodl offer of 1 BTC at 47729.94 EUR, formerly stored as fiat_max 47729.
func TestFiatDenominatedExactMaxAcceptsFullSize(t *testing.T) {
	o := limitOffer("EUR", 0.0021, 1, 100, 47729.94)
	if _, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 1, Fiat: 47729.94}, 47729.94); reason != "" {
		t.Fatalf("full size rejected against exact fiat max: %s", reason)
	}
	if _, reason := checkOfferAmountLimits(o, sizedAmount{BTC: 1.001, Fiat: 47777.67}, 47729.94); !strings.Contains(reason, "above this offer's maximum of 47729.94 EUR") {
		t.Fatalf("want exact max in the reason, got %q", reason)
	}
}

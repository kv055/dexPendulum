package hedge

import "testing"

func TestDefaultVenueProfileByNameKraken(t *testing.T) {
	got, err := DefaultVenueProfileByName("kraken")
	if err != nil {
		t.Fatalf("DefaultVenueProfileByName returned error: %v", err)
	}
	if got.Instrument != "PF_XBTUSD" {
		t.Fatalf("instrument = %q, want PF_XBTUSD", got.Instrument)
	}
	assertFloatClose(t, got.MaxLeverage, 5)
	assertFloatClose(t, got.MaintenanceMarginRate, 0.01)
}

func TestDefaultVenueProfileByNameCoinbase(t *testing.T) {
	got, err := DefaultVenueProfileByName("coinbase")
	if err != nil {
		t.Fatalf("DefaultVenueProfileByName returned error: %v", err)
	}
	if got.Instrument != "BTC-PERP" {
		t.Fatalf("instrument = %q, want BTC-PERP", got.Instrument)
	}
	assertFloatClose(t, got.MaxLeverage, 10)
	assertFloatClose(t, got.MaintenanceMarginRate, 0.01)
}

func TestApplyVenueProfile(t *testing.T) {
	cfg := Config{}
	profile, err := DefaultVenueProfile(VenueCoinbaseFutures)
	if err != nil {
		t.Fatalf("DefaultVenueProfile returned error: %v", err)
	}

	got := ApplyVenueProfile(cfg, profile)
	assertFloatClose(t, got.MaxLeverage, 10)
	assertFloatClose(t, got.MaintenanceMarginRate, 0.01)
}

func TestDefaultVenueProfileByNameRejectsUnknown(t *testing.T) {
	if _, err := DefaultVenueProfileByName("unknown_exchange"); err == nil {
		t.Fatal("expected unsupported venue error")
	}
}

func TestDefaultVenueProfileByNameAcceptsBinance(t *testing.T) {
	for _, name := range []string{"binance", "binance_futures", "Binance Futures"} {
		profile, err := DefaultVenueProfileByName(name)
		if err != nil {
			t.Fatalf("DefaultVenueProfileByName(%q): %v", name, err)
		}
		if profile.Instrument != "BTCUSDT" {
			t.Fatalf("instrument = %q, want BTCUSDT", profile.Instrument)
		}
	}
}

func TestSupportedAndNormalizeInstruments(t *testing.T) {
	if got := DefaultInstrument(VenueBinanceFutures); got != "BTCUSDT" {
		t.Fatalf("binance default = %q, want BTCUSDT", got)
	}
	if got := DefaultInstrument(VenueKrakenFutures); got != "PF_XBTUSD" {
		t.Fatalf("kraken default = %q, want PF_XBTUSD", got)
	}
	if got := DefaultInstrument(VenueCoinbaseFutures); got != "BTC-PERP" {
		t.Fatalf("coinbase default = %q, want BTC-PERP", got)
	}

	opt, err := NormalizeInstrument(VenueBinanceFutures, "")
	if err != nil || opt.Symbol != "BTCUSDT" || !opt.IsDefault {
		t.Fatalf("blank binance instrument = %+v, err=%v", opt, err)
	}
	opt, err = NormalizeInstrument(VenueBinanceFutures, "btcusdc")
	if err != nil || opt.Symbol != "BTCUSDC" || opt.QuoteAsset != "USDC" {
		t.Fatalf("btcusdc = %+v, err=%v", opt, err)
	}
	opt, err = NormalizeInstrument(VenueKrakenFutures, "pf_xbteur")
	if err != nil || opt.Symbol != "PF_XBTEUR" || opt.QuoteAsset != "EUR" {
		t.Fatalf("pf_xbteur = %+v, err=%v", opt, err)
	}
	if _, err := NormalizeInstrument(VenueBinanceFutures, "ETHUSDT"); err == nil {
		t.Fatal("expected unsupported instrument error for ETHUSDT")
	}
	if _, err := NormalizeInstrument(Venue("bitstamp_futures"), "BTCUSD"); err == nil {
		t.Fatal("expected unsupported venue error")
	}
	if v, ok := VenueForProvider("Binance"); !ok || v != VenueBinanceFutures {
		t.Fatalf("VenueForProvider(Binance) = %q, %v", v, ok)
	}
}

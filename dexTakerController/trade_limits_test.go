package main

import "testing"

func TestLiveTradingRequiresBothGatesAndValidLimits(t *testing.T) {
	for _, key := range []string{"ENABLE_LIVE_TRADING", "ENABLE_AUTOMATED_TRADEFLOW_WORKERS", "MAX_TRADE_BTC", "MAX_TRADES_24H"} {
		t.Setenv(key, "")
	}
	if tradeLimits().Enabled {
		t.Fatal("enabled by default")
	}
	t.Setenv("ENABLE_AUTOMATED_TRADEFLOW_WORKERS", "true")
	if tradeLimits().Enabled {
		t.Fatal("workers enabled live trading")
	}
	t.Setenv("ENABLE_LIVE_TRADING", "true")
	for _, key := range []string{"MIN_TRADE_PROFIT_MINOR", "MAX_TRADE_LOSS_EUR_CENTS", "MAX_LOSS_24H_EUR_CENTS"} {
		t.Setenv(key, "0")
		if tradeLimits().Enabled || !tradeLimits().WorkersEnabled {
			t.Fatalf("invalid %s must block only admission", key)
		}
		t.Setenv(key, "25")
	}
	if limits := tradeLimits(); !limits.Enabled || limits.MaxBTC != .001 || limits.MaxTrades24h != 3 {
		t.Fatalf("unexpected limits %+v", limits)
	}
	for _, value := range []string{"0", "-1", "NaN", "Infinity", "invalid"} {
		t.Setenv("MAX_TRADE_BTC", value)
		limits := tradeLimits()
		if limits.Enabled {
			t.Fatalf("accepted cap %q", value)
		}
		if !limits.WorkersEnabled {
			t.Fatalf("invalid MAX_TRADE_BTC=%q must not disable recovery workers", value)
		}
		if limits.MaxBTC != 0 || limits.MaxTrades24h != 0 {
			t.Fatalf("invalid MAX_TRADE_BTC=%q did not zero limits: %+v", value, limits)
		}
	}
	t.Setenv("MAX_TRADE_BTC", ".001")
	t.Setenv("MAX_TRADES_24H", "0")
	limits := tradeLimits()
	if limits.Enabled {
		t.Fatal("accepted invalid count")
	}
	if !limits.WorkersEnabled {
		t.Fatal("invalid MAX_TRADES_24H must not disable recovery workers")
	}
}

func TestPeachPolicyRequiresExplicitOptIn(t *testing.T) {
	for _, value := range []string{"", "false", "invalid", "true"} {
		t.Setenv("ENABLE_PEACH_EXECUTION", value)
		policy := venuePolicyFromEnv()
		allowed, configured := policy.AllowedDEX["peachbitcoin"]
		if !configured || !policy.Enforce || allowed != (value == "true") {
			t.Fatalf("unexpected Peach execution policy for %q: %+v", value, policy)
		}
	}
}

func TestInsecureDevelopmentCannotOperateFunds(t *testing.T) {
	t.Setenv("ALLOW_INSECURE_INTERNAL", "true")
	for _, k := range []string{"ENABLE_LIVE_TRADING", "ENABLE_AUTOMATED_TRADEFLOW_WORKERS", "MAX_MANUAL_WALLET_SATS"} {
		t.Setenv(k, "")
	}
	if err := validateInternalAuth(""); err != nil {
		t.Fatal(err)
	}
	if err := validateInternalAuth("change_me_internal_api_secret"); err == nil {
		t.Fatal("accepted sample secret")
	}
	for k, value := range map[string]string{"ENABLE_LIVE_TRADING": "true", "ENABLE_AUTOMATED_TRADEFLOW_WORKERS": "true", "MAX_MANUAL_WALLET_SATS": "1"} {
		t.Setenv(k, value)
		if validateInternalAuth("") == nil {
			t.Fatalf("%s exposed financial operations without authentication", k)
		}
		if err := validateInternalAuth("test-secret"); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, "")
	}
}

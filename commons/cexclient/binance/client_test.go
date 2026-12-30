package binance

import "testing"

func TestConfigurationDisablesRetries(t *testing.T) {
	cfg := configuration("key", "secret", Options{BaseURL: "https://example.test/"})
	if cfg.Retries != 0 {
		t.Fatalf("Retries = %d, want 0", cfg.Retries)
	}
	if cfg.BasePath != "https://example.test" {
		t.Fatalf("BasePath = %q", cfg.BasePath)
	}
}

func TestFuturesStreamURLs(t *testing.T) {
	for _, tt := range []struct{ override, base string }{
		{"", "wss://fstream.binance.com"},
		{"wss://testnet.example/", "wss://testnet.example"},
	} {
		market, private := FuturesStreamURLs(Options{WebsocketStreamsURL: tt.override}, "BTCUSDC", "key+/=")
		if market != tt.base+"/market/ws/btcusdc@markPrice@1s" {
			t.Errorf("unexpected market endpoint %s", market)
		}
		if private != tt.base+"/private/ws?listenKey=key%2B%2F%3D&events=ACCOUNT_UPDATE" {
			t.Errorf("unexpected private endpoint %s", private)
		}
	}
}

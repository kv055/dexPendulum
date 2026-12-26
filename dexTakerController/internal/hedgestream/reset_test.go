package hedgestream

import (
	"testing"

	"dexTakerController/internal/exchangeconnectors/cex"
)

func TestManagerResetRestartsUpstreamAndClearsStaleSnapshot(t *testing.T) {
	fs := newFakeSource()
	m := NewManager(map[string]SourceFunc{"binance_futures": fs.fn})

	sub, unsub, err := m.Subscribe("binance_futures")
	defer unsub()
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if active := m.ActiveVenues(); len(active) != 1 || active[0] != "binance_futures" {
		t.Fatalf("ActiveVenues = %v, want [binance_futures]", active)
	}

	fs.feed <- cex.HedgePositionUpdate{Venue: "binance_futures", Instrument: "BTCUSDT", MarkPrice: 65000}
	if u := recvWithTimeout(t, sub); u.Instrument != "BTCUSDT" {
		t.Fatalf("initial update = %+v", u)
	}

	if err := m.Reset("binance_futures"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if got := fs.startCount(); got != 2 {
		t.Fatalf("startCount = %d, want 2 after Reset", got)
	}

	fs.feed <- cex.HedgePositionUpdate{Venue: "binance_futures", Instrument: "BTCUSDC", MarkPrice: 66000}
	if u := recvWithTimeout(t, sub); u.Instrument != "BTCUSDC" || u.MarkPrice != 66000 {
		t.Fatalf("post-reset update = %+v, want BTCUSDC/66000", u)
	}
}

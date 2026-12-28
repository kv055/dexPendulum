package hedgestream

import (
	"context"
	"errors"
	"testing"
	"time"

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

	// Both generations share the fake feed. The cancelled reader can
	// otherwise consume the only update intended for its successor.
	select {
	case <-fs.stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("previous source did not stop")
	}
	fs.feed <- cex.HedgePositionUpdate{Venue: "binance_futures", Instrument: "BTCUSDC", MarkPrice: 66000}
	if u := recvWithTimeout(t, sub); u.Instrument != "BTCUSDC" || u.MarkPrice != 66000 {
		t.Fatalf("post-reset update = %+v, want BTCUSDC/66000", u)
	}
}

func TestManagerResetFailureDisconnectsSubscribersAndAllowsRetry(t *testing.T) {
	fs := newFakeSource()
	fail := false
	m := NewManager(map[string]SourceFunc{"venue": func(ctx context.Context) (<-chan cex.HedgePositionUpdate, error) {
		if fail {
			return nil, errors.New("source unavailable")
		}
		return fs.fn(ctx)
	}})
	sub, unsub, err := m.Subscribe("venue")
	if err != nil {
		t.Fatal(err)
	}
	other, stop, err := m.Subscribe("venue")
	if err != nil {
		t.Fatal(err)
	}
	fail = true
	if m.Reset("venue") == nil || len(m.ActiveVenues()) != 0 {
		t.Fatal("failed reset left an active venue")
	}
	for _, ch := range []<-chan cex.HedgePositionUpdate{sub, other} {
		select {
		case _, ok := <-ch:
			if ok {
				t.Fatal("unexpected update")
			}
		default:
			t.Fatal("subscriber orphaned after failure")
		}
	}
	fail = false
	_, closeNew, err := m.Subscribe("venue")
	if err != nil {
		t.Fatal(err)
	}
	defer closeNew()
	unsub()
	stop()
	if len(m.ActiveVenues()) != 1 {
		t.Fatal("old unsubscribe cancelled new stream")
	}
}

func TestManagerUpstreamExitDisconnectsSubscribers(t *testing.T) {
	upstream := make(chan cex.HedgePositionUpdate)
	m := NewManager(map[string]SourceFunc{"venue": func(context.Context) (<-chan cex.HedgePositionUpdate, error) {
		return upstream, nil
	}})
	sub, unsub, err := m.Subscribe("venue")
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	close(upstream)
	select {
	case _, ok := <-sub:
		if ok || len(m.ActiveVenues()) != 0 {
			t.Fatal("closed upstream still active")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber orphaned after source exit")
	}
}

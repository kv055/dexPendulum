package main

import (
	"bytes"
	"testing"
)

func TestSellerSignalsInvalidateLivePayload(t *testing.T) {
	old := hub
	t.Cleanup(func() { hub = old })
	hub = &LiveHub{subscribers: map[chan []byte]liveSubscription{}}
	hub.setOffers([]LiveOffer{{ID: 1, Exchange: "hodlhodl", FiatCurrency: "EUR", Direction: "bid", Price: 100, ReferencePrice: 100}})
	sub := liveSubscription{cex: "kraken", fiat: "EUR"}
	first := hub.computePayload(100, sub)
	hub.mergeSellerSignals(map[int64]map[string]any{1: {"review_patch": true}})
	after := hub.computePayload(100, sub)
	hub.rebuildRouteBook()
	rebuilt := hub.computePayload(100, sub)
	t.Log("unchanged", bytes.Equal(first, after), "visible before rebuild", bytes.Contains(after, []byte("review_patch")), "visible after rebuild", bytes.Contains(rebuilt, []byte("review_patch")))
	if !bytes.Contains(rebuilt, []byte("review_patch")) {
		t.Fatal("missing signal even after rebuild")
	}
	if !bytes.Contains(after, []byte("review_patch")) {
		t.Error("stale after merge")
	}
}

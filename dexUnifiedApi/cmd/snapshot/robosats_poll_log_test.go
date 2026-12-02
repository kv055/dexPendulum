package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// The Venue connectivity dashboard splits RoboSats reliability per
// coordinator from these events, so each polled coordinator must log exactly
// one "robosats coordinator poll" event carrying its alias and outcome.
func TestRobosatsCoordinatorPollEvents(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "down.test":
			return nil, errors.New("socks connect: general SOCKS server failure")
		case "badgateway.test":
			return jsonResponse(http.StatusBadGateway, `{"detail":"upstream unavailable"}`), nil
		case "empty.test":
			return jsonResponse(http.StatusNotFound, `{"not_found":"No orders found"}`), nil
		default:
			return jsonResponse(http.StatusOK, `[{"id": 7, "price": 60000, "premium": 0, "amount": 600,
				"min_amount": 0, "max_amount": 0, "payment_method": "SEPA", "bond_size": 3}]`), nil
		}
	})}

	result := fetchRobosatsCurrencyFrom(context.Background(), "ask", "EUR", 60000, client, []robosatsCoordinator{
		{Alias: "temple", Onion: "http://down.test"},
		{Alias: "lake", Onion: "http://badgateway.test"},
		{Alias: "freeport", Onion: "http://empty.test"},
		{Alias: "bazaar", Onion: "http://ok.test"},
	})
	if result == nil || result.status() != fetchStatusIncomplete {
		t.Fatalf("result = %+v, want an incomplete fetch", result)
	}

	type event struct {
		Level       string `json:"level"`
		Msg         string `json:"msg"`
		Exchange    string `json:"exchange"`
		Coordinator string `json:"coordinator"`
		Outcome     string `json:"outcome"`
		OK          bool   `json:"ok"`
		HTTPStatus  int    `json:"http_status"`
		OfferCount  int    `json:"offer_count"`
		Error       string `json:"error"`
	}
	got := map[string]event{}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var e event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if e.Msg != "robosats coordinator poll" {
			continue
		}
		if _, dup := got[e.Coordinator]; dup {
			t.Fatalf("coordinator %q logged more than one poll event", e.Coordinator)
		}
		got[e.Coordinator] = e
	}

	want := map[string]event{
		"temple":   {Level: "WARN", Outcome: robosatsPollRequestError, OK: false, HTTPStatus: 0},
		"lake":     {Level: "WARN", Outcome: robosatsPollHTTPError, OK: false, HTTPStatus: http.StatusBadGateway},
		"freeport": {Level: "INFO", Outcome: "answered", OK: true, HTTPStatus: http.StatusNotFound, OfferCount: 0},
		"bazaar":   {Level: "INFO", Outcome: "answered", OK: true, HTTPStatus: http.StatusOK, OfferCount: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("poll events for %d coordinators, want %d: %+v", len(got), len(want), got)
	}
	for alias, w := range want {
		e, ok := got[alias]
		if !ok {
			t.Fatalf("no poll event for coordinator %q", alias)
		}
		if e.Exchange != "robosats" || e.Level != w.Level || e.Outcome != w.Outcome || e.OK != w.OK ||
			e.HTTPStatus != w.HTTPStatus || e.OfferCount != w.OfferCount {
			t.Errorf("coordinator %q event = %+v, want %+v", alias, e, w)
		}
	}
	if got["temple"].Error == "" {
		t.Error("request_error event carries no error text")
	}
}

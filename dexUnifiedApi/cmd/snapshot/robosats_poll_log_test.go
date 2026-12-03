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
// coordinator from these events, so each request to a coordinator must log
// exactly one "robosats coordinator poll" event carrying its alias, attempt
// and outcome. A transport failure is retried once and logs both attempts.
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
		Attempt     int    `json:"attempt"`
		Outcome     string `json:"outcome"`
		OK          bool   `json:"ok"`
		HTTPStatus  int    `json:"http_status"`
		OfferCount  int    `json:"offer_count"`
		Error       string `json:"error"`
	}
	type key struct {
		coordinator string
		attempt     int
	}
	got := map[key]event{}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var e event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if e.Msg != "robosats coordinator poll" {
			continue
		}
		k := key{e.Coordinator, e.Attempt}
		if _, dup := got[k]; dup {
			t.Fatalf("coordinator %q attempt %d logged more than one poll event", e.Coordinator, e.Attempt)
		}
		got[k] = e
	}

	// Only temple's transport failure is retried; lake's HTTP 502 is not.
	want := map[key]event{
		{"temple", 1}:   {Level: "WARN", Outcome: robosatsPollRequestError, OK: false, HTTPStatus: 0},
		{"temple", 2}:   {Level: "WARN", Outcome: robosatsPollRequestError, OK: false, HTTPStatus: 0},
		{"lake", 1}:     {Level: "WARN", Outcome: robosatsPollHTTPError, OK: false, HTTPStatus: http.StatusBadGateway},
		{"freeport", 1}: {Level: "INFO", Outcome: "answered", OK: true, HTTPStatus: http.StatusNotFound, OfferCount: 0},
		{"bazaar", 1}:   {Level: "INFO", Outcome: "answered", OK: true, HTTPStatus: http.StatusOK, OfferCount: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d poll events, want %d: %+v", len(got), len(want), got)
	}
	for k, w := range want {
		e, ok := got[k]
		if !ok {
			t.Fatalf("no poll event for coordinator %q attempt %d", k.coordinator, k.attempt)
		}
		if e.Exchange != "robosats" || e.Level != w.Level || e.Outcome != w.Outcome || e.OK != w.OK ||
			e.HTTPStatus != w.HTTPStatus || e.OfferCount != w.OfferCount {
			t.Errorf("coordinator %q attempt %d event = %+v, want %+v", k.coordinator, k.attempt, e, w)
		}
	}
	if got[key{"temple", 1}].Error == "" {
		t.Error("request_error event carries no error text")
	}
}

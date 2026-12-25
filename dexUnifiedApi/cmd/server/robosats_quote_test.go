package main

import (
	"commons/apierror"
	"context"
	"dexunifiedapi/internal/testdb"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNativeQuoteUsesAuthenticatedMMBoundary(t *testing.T) {
	old := internalAPISecret
	internalAPISecret = "test-secret"
	defer func() { internalAPISecret = old }()
	bad := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/robosats/quote" || r.Header.Get("X-Internal-Secret") != "test-secret" {
			t.Errorf("wrong quote boundary")
		}
		var input map[string]string
		_ = json.NewDecoder(r.Body).Decode(&input)
		if input["offer_id"] != "42" || input["amount"] != "100" || input["fiat_currency"] != "EUR" || input["venue_coordinator_id"] != "lake" {
			t.Errorf("wrong quote input: %+v", input)
		}
		terms := roboNativeTerms{CoordinatorID: "lake", OrderID: "42", FiatAmount: "100.00", Currency: "EUR", PaymentMethod: "SEPA", PrincipalSat: 100000, MaxBondSat: 3000, MaxEscrowSat: 100100, ExpiresAt: time.Now().Add(time.Minute)}
		if bad {
			terms.OrderID = "43"
		}
		_ = json.NewEncoder(w).Encode(terms)
	}))
	defer upstream.Close()
	t.Setenv("TAKER_CONTROLLER_API_URL", upstream.URL)
	id := "lake:42"
	offer := &LiveOffer{OfferID: &id, VenueCoordinatorID: "lake", FiatCurrency: "EUR"}
	request := executionQuoteRequest{Amount: "100", Unit: "fiat"}
	terms, err := loadRoboNativeTerms(context.Background(), request, offer, "SEPA")
	if err != nil || terms.MaxEscrowSat != 100100 {
		t.Fatalf("quote: %+v %v", terms, err)
	}
	bad = true
	if _, err := loadRoboNativeTerms(context.Background(), request, offer, "SEPA"); err == nil {
		t.Fatal("changed native order accepted")
	}
}

func TestNativeQuoteRelaysTheControllersReason(t *testing.T) {
	old := internalAPISecret
	internalAPISecret = "test-secret"
	defer func() { internalAPISecret = old }()
	id := "42"
	offer := &LiveOffer{OfferID: &id, VenueCoordinatorID: "lake", FiatCurrency: "EUR"}
	request := executionQuoteRequest{Amount: "100", Unit: "fiat"}

	answer := func(status int, body string) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(upstream.Close)
		t.Setenv("TAKER_CONTROLLER_API_URL", upstream.URL)
	}

	answer(http.StatusServiceUnavailable, `{"error":"RoboSats trading is turned off on this server.","code":"robosats_disabled"}`)
	_, err := loadRoboNativeTerms(context.Background(), request, offer, "SEPA")
	ae, ok := apierror.As(err)
	if !ok || ae.Code != "robosats_disabled" || ae.Message != "RoboSats trading is turned off on this server." || ae.Status != http.StatusServiceUnavailable {
		t.Fatalf("relayed error = %+v (%v)", ae, err)
	}

	answer(http.StatusConflict, "")
	_, err = loadRoboNativeTerms(context.Background(), request, offer, "SEPA")
	if ae, _ := apierror.As(err); ae == nil || !strings.Contains(ae.Message, "without saying why") {
		t.Fatalf("empty refusal = %v", err)
	}

	t.Setenv("TAKER_CONTROLLER_API_URL", "http://127.0.0.1:1")
	_, err = loadRoboNativeTerms(context.Background(), request, offer, "SEPA")
	if apierror.CodeOf(err) != "taker_controller_unreachable" {
		t.Fatalf("unreachable controller = %v", err)
	}
}

func TestExecutionQuoteErrorsAreJSONForTheOperator(t *testing.T) {
	rec := httptest.NewRecorder()
	handleExecutionQuotes(rec, httptest.NewRequest(http.MethodPost, "/api/execution-quotes", strings.NewReader(`{"amount":"0","unit":"fiat"}`)))
	var body apierror.Body
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if rec.Code != http.StatusBadRequest || body.Code != "invalid_amount" || !strings.HasPrefix(body.Error, "Enter an amount greater than zero") {
		t.Fatalf("status %d body %+v", rec.Code, body)
	}
}

func TestRoboSatsPersistedQuoteSeparatesListingAndNativeOrder(t *testing.T) {
	oldDB, oldHub, oldSecret := db, hub, internalAPISecret
	t.Cleanup(func() { db, hub, internalAPISecret = oldDB, oldHub, oldSecret })
	db = testdb.Open(t)
	internalAPISecret = "test-secret"
	if _, err := db.Exec(`INSERT INTO offers(id,exchange,fiat_currency,direction,price,offer_id,venue_coordinator_id,payment_methods,is_live)
 VALUES (1,'robosats','EUR','bid',100000,'lake:42','lake',ARRAY['SEPA'],TRUE),
 (2,'robosats','EUR','bid',100000,'temple:42','temple',ARRAY['SEPA'],TRUE)`); err != nil {
		t.Fatal(err)
	}
	offers, err := newLiveOfferRepository(db).Load(context.Background())
	if err != nil || len(offers) != 2 {
		t.Fatalf("load listings: %v %v", offers, err)
	}
	for i := range offers {
		offers[i].ReferencePrice = 95000
	}
	amountLimit := 1000.0
	hub = &LiveHub{offers: offers, bookRevision: 1, routingSettings: transactionalRoutingSettings{ConfigVersion: 1, TradeMode: "hedgefull_single_collateral", TargetDirection: "bid", FiatCurrency: "EUR", AmountFiat: &amountLimit}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in["venue_coordinator_id"] != "lake" || in["offer_id"] != "42" {
			t.Errorf("quote input: %v, %v", in, err)
		}
		_ = json.NewEncoder(w).Encode(roboNativeTerms{CoordinatorID: "lake", OrderID: "42", Price: "100000", BondPercent: "3", FiatAmount: "100.00", Currency: "EUR", PaymentMethod: "SEPA", PrincipalSat: 100000, MaxBondSat: 3000, MaxEscrowSat: 100100, ExpiresAt: time.Now().Add(2 * time.Minute)})
	}))
	defer upstream.Close()
	t.Setenv("TAKER_CONTROLLER_API_URL", upstream.URL)
	req := httptest.NewRequest(http.MethodPost, "/api/execution-quotes", strings.NewReader(`{"offer_db_id":1,"exchange":"robosats","offer_id":"lake:42","venue_coordinator_id":"lake","amount":"100","unit":"fiat","payment_method":"SEPA"}`))
	rec := httptest.NewRecorder()
	handleExecutionQuotes(rec, req)
	var resp executionQuoteResponse
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.OfferID != "42" || resp.CoordinatorID != "lake" {
		t.Fatalf("quote HTTP %d: %s", rec.Code, rec.Body)
	}
	var matched bool
	err = db.QueryRow(`SELECT offer_db_id=1 AND offer_id='42' AND coordinator_id='lake' AND native_terms->>'offer_id'='42' FROM execution_quotes WHERE id=?`, resp.QuoteID).Scan(&matched)
	if err != nil || !matched {
		t.Fatalf("stored identity mismatch: %v", err)
	}
}

func TestRoboSatsBTCUnitQuoteAcceptsFiatRoundTripAndRejectsDrift(t *testing.T) {
	oldDB, oldHub, oldSecret := db, hub, internalAPISecret
	t.Cleanup(func() { db, hub, internalAPISecret = oldDB, oldHub, oldSecret })
	db = testdb.Open(t)
	internalAPISecret = "test-secret"
	if _, err := db.Exec(`INSERT INTO offers(id,exchange,fiat_currency,direction,price,offer_id,venue_coordinator_id,payment_methods,is_live)
 VALUES (1,'robosats','EUR','bid',87342.15,'lake:42','lake',ARRAY['SEPA'],TRUE)`); err != nil {
		t.Fatal(err)
	}
	offers, err := newLiveOfferRepository(db).Load(context.Background())
	if err != nil || len(offers) != 1 {
		t.Fatalf("load listings: %v %v", offers, err)
	}
	offers[0].ReferencePrice = 82000
	amountLimit := 1000.0
	hub = &LiveHub{offers: offers, bookRevision: 1, routingSettings: transactionalRoutingSettings{ConfigVersion: 1, TradeMode: "hedgeless_double_collateral", TargetDirection: "bid", FiatCurrency: "EUR", AmountFiat: &amountLimit}}

	fiatResp := "436.71"
	principalSat := int64(499999) // 0.005 * 87342.15 = 436.71075 -> 436.71 -> ceil(436.71/87342.15*1e8) = 499999 sats (0.00499999 != 0.005)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(roboNativeTerms{
			CoordinatorID: "lake",
			OrderID:       "42",
			Price:         "87342.15",
			BondPercent:   "3",
			FiatAmount:    fiatResp,
			Currency:      "EUR",
			PaymentMethod: "SEPA",
			PrincipalSat:  principalSat,
			MaxBondSat:    15038,
			MaxEscrowSat:  501755,
			ExpiresAt:     time.Now().Add(2 * time.Minute),
		})
	}))
	defer upstream.Close()
	t.Setenv("TAKER_CONTROLLER_API_URL", upstream.URL)

	// Valid BTC-unit RoboSats quote round-trips through 2-decimal EUR cleanly.
	req := httptest.NewRequest(http.MethodPost, "/api/execution-quotes", strings.NewReader(`{"offer_db_id":1,"exchange":"robosats","offer_id":"lake:42","venue_coordinator_id":"lake","amount":"0.005","unit":"btc","payment_method":"SEPA"}`))
	rec := httptest.NewRecorder()
	handleExecutionQuotes(rec, req)
	var resp executionQuoteResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.FiatAmount != 436.71 || resp.BTCAmount != 0.00499999 {
		t.Fatalf("BTC-unit RoboSats quote failed: HTTP %d: %s", rec.Code, rec.Body)
	}

	// Sub-satoshi precision must still be rejected.
	req = httptest.NewRequest(http.MethodPost, "/api/execution-quotes", strings.NewReader(`{"offer_db_id":1,"exchange":"robosats","offer_id":"lake:42","venue_coordinator_id":"lake","amount":"0.005000001","unit":"btc","payment_method":"SEPA"}`))
	rec = httptest.NewRecorder()
	handleExecutionQuotes(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("sub-satoshi input accepted: HTTP %d: %s", rec.Code, rec.Body)
	}

	// Materially mismatched fiat from coordinator must still be rejected.
	fiatResp = "450.00"
	principalSat = 515215
	req = httptest.NewRequest(http.MethodPost, "/api/execution-quotes", strings.NewReader(`{"offer_db_id":1,"exchange":"robosats","offer_id":"lake:42","venue_coordinator_id":"lake","amount":"0.005","unit":"btc","payment_method":"SEPA"}`))
	rec = httptest.NewRecorder()
	handleExecutionQuotes(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("mismatched coordinator fiat accepted: HTTP %d: %s", rec.Code, rec.Body)
	}
}

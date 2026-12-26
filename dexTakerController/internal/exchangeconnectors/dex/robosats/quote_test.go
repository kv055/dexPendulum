package robosats

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNativeQuoteUsesCoordinatorPriceAndIncludesSellerFee(t *testing.T) {
	var p Position
	raw := `{"id":42,"status":1,"type":0,"currency":2,"has_range":true,"min_amount":"50","max_amount":"200","payment_method":"SEPA","price_now":"100000","bond_size":"3","expires_at":"2030-01-01T00:00:00Z"}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	q, err := quoteFromPosition(&p, QuoteInput{OrderID: "42", CoordinatorID: "coord", Amount: "100", Unit: "fiat", Currency: "EUR", PaymentMethod: "SEPA"}, "0.001", "node", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if q.PrincipalSat != 100000 || q.MaxBondSat != 3000 || q.MaxEscrowSat != 100100 {
		t.Fatalf("unexpected caps: %+v", q)
	}
	p.Status = StatusPaused
	if _, err = quoteFromPosition(&p, QuoteInput{OrderID: "42"}, "0.001", "node", time.Now()); err == nil {
		t.Fatal("paused order quoted")
	}
}

func TestDecimalRejectsNonDecimalInput(t *testing.T) {
	for _, s := range []string{"NaN", "Inf", "1/2", "1e8", "-1", ""} {
		if _, err := decimal(s); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
}

func TestRoboSatsQuoteAndTakeUseNativeOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/robot/":
			_, _ = w.Write([]byte(`{}`))
		case "/api/info/":
			_ = json.NewEncoder(w).Encode(map[string]any{"network": "mainnet", "node_id": strings.Repeat("a", 66), "taker_fee": 0.001})
		case "/api/order/":
			if r.URL.Query().Get("order_id") != "42" {
				t.Errorf("unexpected order URL: %s", r.URL)
			}
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"id":42,"type":0,"status":3,"is_taker":true,"is_seller":true}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":42,"status":1,"type":0,"currency":2,"has_range":true,"min_amount":"50","max_amount":"200","payment_method":"SEPA","price_now":"100000","bond_size":"3","expires_at":"2099-01-01T00:00:00Z"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := NewClient(Config{BaseURL: srv.URL})
	input := QuoteInput{CoordinatorID: "lake", OrderID: "lake:42", Amount: "100", Unit: "fiat", Currency: "EUR", PaymentMethod: "SEPA"}
	terms, err := client.Quote(context.Background(), input)
	if err != nil || terms.OrderID != "42" || terms.CoordinatorID != "lake" {
		t.Fatalf("quote %+v: %v", terms, err)
	}
	pos, err := client.TakeOfferWithAmount(context.Background(), terms.OrderID, terms.FiatAmount)
	if err != nil || pos.ID != "42" || !pos.IsTaker {
		t.Fatalf("take %+v: %v", pos, err)
	}
	input.OrderID = "temple:42"
	if _, err := client.Quote(context.Background(), input); err == nil {
		t.Fatal("cross-coordinator quote accepted")
	}
	req := reviewRequest()
	req.Terms = terms
	if err := validateTakeRequest(req); err == nil {
		t.Fatal("cross-coordinator take accepted")
	}
}

func TestRoboSatsConfigurationCannotRedirectFederatedOrder(t *testing.T) {
	endpoints := DefaultCoordinatorURLs
	registry, err := MergeFederation(RegistryFromOnions(endpoints), []byte(`{"LakeBitcoin":{"federated":true,"shortAlias":"lake","mainnet":{"onion":"`+endpoints[0]+`"}}}`))
	if err != nil || registry["lake"] != endpoints[0] || registry["LakeBitcoin"] != endpoints[0] {
		t.Fatalf("registry %v: %v", registry, err)
	}
	conflicts := AddConfiguredCoordinators(registry, "lake="+endpoints[1]+",other="+endpoints[0], "")
	if len(conflicts) != 1 || registry["lake"] != "" || registry["other"] != endpoints[0] {
		t.Fatalf("unexpected alias binding: %v conflicts %v", registry, conflicts)
	}
}

func TestCheckPositionAllowsFavorableAndBoundedFloatingDrift(t *testing.T) {
	makePos := func(priceNow, bond, fixedPrice string) *Position {
		var p Position
		extra := ""
		if fixedPrice != "" {
			extra = `,"price":"` + fixedPrice + `"`
		}
		raw := `{"id":42,"status":1,"type":0,"currency":2,"has_range":true,"min_amount":"50","max_amount":"200","payment_method":"SEPA","price_now":"` + priceNow + `","bond_size":"` + bond + `","expires_at":"2099-01-01T00:00:00Z"` + extra + `}`
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		return &p
	}

	now := time.Now()
	floating := makePos("100000", "3", "")
	terms, err := quoteFromPosition(floating, QuoteInput{OrderID: "42", CoordinatorID: "lake", Amount: "100", Unit: "fiat", Currency: "EUR", PaymentMethod: "SEPA"}, "0.001", "node", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyFloatingSlippage(terms, floating, 25); err != nil {
		t.Fatal(err)
	}
	if terms.MaxPriceDriftBps != 25 || terms.MaxEscrowSat <= 100100 {
		t.Fatalf("floating cushion not applied: %+v", terms)
	}
	// Exact decimal equivalence (100000 vs 100000.00, 3 vs 3.0) passes.
	if err := terms.CheckPosition(makePos("100000.00", "3.0", ""), now); err != nil {
		t.Fatalf("equivalent decimals rejected: %v", err)
	}
	// Favorable seller price increase (+0.5% EUR/BTC -> fewer sats for same EUR) passes.
	if err := terms.CheckPosition(makePos("100500", "3", ""), now); err != nil {
		t.Fatalf("favorable price move rejected: %v", err)
	}
	// Small downward dip within 0.25% slippage cushion passes.
	if err := terms.CheckPosition(makePos("99800", "3", ""), now); err != nil {
		t.Fatalf("bounded downward drift rejected: %v", err)
	}
	// Exact lower boundary (-0.25% -> 99750) passes cleanly without rounding mismatch.
	if err := terms.CheckPosition(makePos("99750", "3", ""), now); err != nil {
		t.Fatalf("exact boundary drift rejected: %v", err)
	}
	// Downward drift beyond 0.25% cushion (-0.5% -> 99500) must be rejected.
	if err := terms.CheckPosition(makePos("99500", "3", ""), now); err == nil {
		t.Fatal("unfavorable drift past cushion accepted")
	}
	// Extreme upward anomaly (+10%) must be rejected as sanity guard.
	if err := terms.CheckPosition(makePos("110000", "3", ""), now); err == nil {
		t.Fatal("extreme upward price anomaly accepted")
	}
	// Bond percentage increase must always be rejected.
	if err := terms.CheckPosition(makePos("100000", "4", ""), now); err == nil {
		t.Fatal("bond size change accepted")
	}

	// Fixed-price orders must not be padded with floating slippage.
	fixed := makePos("100000", "3", "100000")
	fixedTerms, err := quoteFromPosition(fixed, QuoteInput{OrderID: "42", CoordinatorID: "lake", Amount: "100", Unit: "fiat", Currency: "EUR", PaymentMethod: "SEPA"}, "0.001", "node", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyFloatingSlippage(fixedTerms, fixed, 25); err != nil {
		t.Fatal(err)
	}
	if fixedTerms.MaxEscrowSat != 100100 || fixedTerms.MaxPriceDriftBps != 0 {
		t.Fatalf("fixed-price order unexpectedly padded: %+v", fixedTerms)
	}
}

func TestGetChatMessagesHandlesPlaintextSystemMessagesAndFailsCorruptPGP(t *testing.T) {
	selfID, err := NewIdentity("chat-system-self-token-0001")
	if err != nil {
		t.Fatal(err)
	}
	peerID, err := NewIdentity("chat-system-peer-token-0002")
	if err != nil {
		t.Fatal(err)
	}
	selfKey, err := unlockedEntity(selfID.EncPrivKeyArmored, "chat-system-self-token-0001")
	if err != nil {
		t.Fatal(err)
	}
	peerKey, err := unlockedEntity(peerID.EncPrivKeyArmored, "chat-system-peer-token-0002")
	if err != nil {
		t.Fatal(err)
	}
	peerCipher, err := encryptChatMessage("Sent SEPA payment", peerKey, selfKey)
	if err != nil {
		t.Fatal(err)
	}

	var chatPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/robot/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"public_key":            selfID.PublicKeyArmored,
				"encrypted_private_key": selfID.EncPrivKeyArmored,
			})
		case "/api/chat/":
			_ = json.NewEncoder(w).Encode(chatPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(Config{BaseURL: srv.URL, AuthToken: "chat-system-self-token-0001"})

	// 1. Plaintext coordinator system notice alongside encrypted peer message succeeds with Own=false.
	chatPayload = map[string]any{
		"peer_connected": true,
		"peer_pubkey":    peerID.PublicKeyArmored,
		"messages": []map[string]any{
			{"index": 0, "nick": "Coordinator", "message": "Escrow locked. Proceed with fiat payment."},
			{"index": 1, "nick": "PeerBot", "message": peerCipher},
		},
	}
	thread, err := client.GetChatMessages(context.Background(), "42")
	if err != nil {
		t.Fatalf("GetChatMessages with system message failed: %v", err)
	}
	if len(thread.Messages) != 2 || thread.Messages[0].Plaintext != "Escrow locked. Proceed with fiat payment." || thread.Messages[0].Own {
		t.Fatalf("unexpected system message: %+v", thread.Messages)
	}
	if thread.Messages[1].Plaintext != "Sent SEPA payment" || thread.Messages[1].Own {
		t.Fatalf("unexpected peer message: %+v", thread.Messages[1])
	}

	// 2. Corrupted PGP-armored message still fails closed.
	chatPayload["messages"] = []map[string]any{
		{"index": 0, "nick": "PeerBot", "message": "-----BEGIN PGP MESSAGE-----\ncorrupt\n-----END PGP MESSAGE-----"},
	}
	if _, err := client.GetChatMessages(context.Background(), "42"); err == nil {
		t.Fatal("corrupted PGP chat message was not rejected")
	}

	// 3. Malformed peer_pubkey returns an explicit parse error.
	chatPayload = map[string]any{
		"peer_pubkey": "not-a-valid-pgp-key",
		"messages":    []map[string]any{},
	}
	if _, err := client.GetChatMessages(context.Background(), "42"); err == nil || !strings.Contains(err.Error(), "parse peer public key") {
		t.Fatalf("malformed peer_pubkey err = %v", err)
	}
}

func TestRoboSatsPaymentMethodMatchesMultiMethodAndAliases(t *testing.T) {
	now := time.Now().UTC()
	var p Position
	raw := `{"id":42,"status":1,"type":0,"currency":2,"has_range":true,"min_amount":"50","max_amount":"500","payment_method":"Revolut Instant SEPA","price_now":"100000","bond_size":"3","expires_at":"2099-01-01T00:00:00Z"}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Revolut", "SEPA Instant", "Instant SEPA", "Revolut Instant SEPA"} {
		terms, err := quoteFromPosition(&p, QuoteInput{OrderID: "42", CoordinatorID: "lake", Amount: "100", Unit: "fiat", Currency: "EUR", PaymentMethod: want}, "0.001", "node", now)
		if err != nil {
			t.Fatalf("quoteFromPosition(%q) rejected valid method: %v", want, err)
		}
		if err := terms.CheckPosition(&p, now); err != nil {
			t.Fatalf("CheckPosition(%q) rejected valid method: %v", want, err)
		}
	}
	if _, err := quoteFromPosition(&p, QuoteInput{OrderID: "42", CoordinatorID: "lake", Amount: "100", Unit: "fiat", Currency: "EUR", PaymentMethod: "Wise"}, "0.001", "node", now); err == nil {
		t.Fatal("unrelated payment method Wise was accepted")
	}
}

func TestDecryptChatMessageAllowsUnknownMediatorKey(t *testing.T) {
	selfID, err := NewIdentity("mediator-self-token-00000001")
	if err != nil {
		t.Fatal(err)
	}
	peerID, err := NewIdentity("mediator-peer-token-00000002")
	if err != nil {
		t.Fatal(err)
	}
	mediatorID, err := NewIdentity("mediator-coord-token-0000003")
	if err != nil {
		t.Fatal(err)
	}
	selfKey, _ := unlockedEntity(selfID.EncPrivKeyArmored, "mediator-self-token-00000001")
	peerPub, _ := readArmoredEntity(peerID.PublicKeyArmored)
	mediatorKey, _ := unlockedEntity(mediatorID.EncPrivKeyArmored, "mediator-coord-token-0000003")
	selfPub, _ := readArmoredEntity(selfID.PublicKeyArmored)

	cipher, err := encryptChatMessage("Coordinator dispute notice", mediatorKey, selfPub)
	if err != nil {
		t.Fatal(err)
	}
	got, own, err := decryptChatMessageAuthenticated(cipher, selfKey, peerPub)
	if err != nil {
		t.Fatalf("unknown mediator signature broke chat polling: %v", err)
	}
	if got != "Coordinator dispute notice" || own {
		t.Fatalf("got=(%q, own=%v)", got, own)
	}
}

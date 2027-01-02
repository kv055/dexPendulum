package robosats

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/releaseerr"
)

type lostResponseWallet struct {
	*fakeWallet
	sends int
}

func (w *lostResponseWallet) HoldPayment(context.Context, string, string, int64) (string, error) {
	w.sends++
	return "", context.DeadlineExceeded
}

func TestInterruptedHoldObserverRecoversExpiredInvoiceByHash(t *testing.T) {
	store := &memoryStore{}
	wallet := &lostResponseWallet{fakeWallet: &fakeWallet{}}
	c := &Coordinator{Store: store, Wallet: wallet}
	s, _ := store.CreateRoboSatsSession(context.Background(), &Session{Request: TakeRequest{RequestID: 1, RoutingFeeSat: 10}, Payments: map[string]*Payment{"bond": {Purpose: "bond", Invoice: "invoice", Hash: "hash", Status: "requested", ExpiresAt: time.Now().Add(time.Hour)}}})
	if err := c.submitPending(context.Background(), s); err != context.DeadlineExceeded {
		t.Fatalf("lost observer: %v", err)
	}
	s, _ = store.LoadRoboSatsSession(context.Background(), 1)
	if !s.Payments["bond"].Attempted {
		t.Fatal("send intent was not durable")
	}
	s.Payments["bond"].ExpiresAt = time.Now().Add(-time.Minute)
	if err := c.submitPending(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if wallet.sends != 1 || !s.Payments["bond"].Submitted {
		t.Fatal("accepted HTLC was resent or not reconciled")
	}
}

type identityAPI struct {
	*fakeOrderAPI
	identity *Identity
}

func (a identityAPI) Identity() *Identity { return a.identity }

func TestAdmissionIdentitySurvivesCredentialAndRegistryRotation(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	id, err := NewIdentity("original-robot")
	if err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{Registry: map[string]string{"lake": "http://original.onion"}, Token: func(context.Context, int64) (string, error) { return "original-robot", nil }, Dial: func(string, string) (OrderAPI, error) { return identityAPI{&fakeOrderAPI{}, id}, nil }}
	s := &Session{Request: TakeRequest{CredentialID: 7, CoordinatorID: "lake", QuoteID: "q"}}
	if err := c.SnapshotIdentity(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.RecoveryEncrypted, "original-robot") || s.Request.TokenFingerprint == AuthHeaderToken("original-robot") {
		t.Fatal("recovery credential not protected")
	}
	c.Token = func(context.Context, int64) (string, error) { return "", fmt.Errorf("credential deactivated") }
	c.Dial = func(string, string) (OrderAPI, error) { return nil, fmt.Errorf("alias rotated") }
	c.Registry["lake"] = "http://new.onion"
	c.DialPinned = func(url, token string) (OrderAPI, error) {
		if url != "http://original.onion" || token != "original-robot" {
			t.Fatal("bound identity changed")
		}
		return NewClient(Config{BaseURL: url, AuthToken: token}), nil
	}
	api, err := c.SessionAPI(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if api.Identity().PublicKeyArmored != strings.TrimSpace(id.PublicKeyArmored) {
		t.Fatal("registered keys were regenerated")
	}
}

type lostChatAPI struct {
	*fakeOrderAPI
	sends int
}

func (a *lostChatAPI) SendChatMessage(_ context.Context, _ string, text string) error {
	a.sends++
	a.chats = &ChatThread{Messages: []ChatMessage{{Nick: "me", Plaintext: text, Own: true}}}
	return context.DeadlineExceeded
}
func TestChatLostAcknowledgementIsNotSentTwice(t *testing.T) {
	api := &lostChatAPI{fakeOrderAPI: &fakeOrderAPI{positions: map[string]*Position{"42": {ID: "42", IsTaker: true, IsSeller: true, Status: StatusSendingFiat, EscrowLocked: true}}}}
	store := &memoryStore{}
	_, _ = store.CreateRoboSatsSession(context.Background(), &Session{Request: TakeRequest{RequestID: 1, OrderID: "42"}, Payments: map[string]*Payment{}, Funded: true, RobotNick: "me"})
	c := &Coordinator{Store: store, Wallet: &fakeWallet{}, Token: func(context.Context, int64) (string, error) { return "robot", nil }, Dial: func(string, string) (OrderAPI, error) { return api, nil }}
	if err := c.ReconcileChat(context.Background(), 1, "original template", "me"); err == nil {
		t.Fatal("lost acknowledgement not reported")
	}
	if err := c.ReconcileChat(context.Background(), 1, "edited template", "me"); err != nil {
		t.Fatal(err)
	}
	s, _ := store.LoadRoboSatsSession(context.Background(), 1)
	if api.sends != 1 || !s.ChatSent || s.ChatTemplate != "original template" || s.ChatError != "" {
		t.Fatalf("chat recovery: %+v sends=%d", s, api.sends)
	}
}

func TestProtocolDoesNotDefaultMalformedStatusToZero(t *testing.T) {
	for _, raw := range []string{`{"type":0}`, `{"type":0,"status":"3garbage"}`, `{"type":null,"status":1}`, `{"type":0,"status":1.5}`} {
		var pos Position
		if err := json.Unmarshal([]byte(raw), &pos); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestRoboSatsReleaseUsesPinnedSessionAndNativeID(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	ctx := context.Background()
	id, err := NewIdentity("original-robot")
	if err != nil {
		t.Fatal(err)
	}
	status, posts := StatusFiatSent, 0
	locked, down := true, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == down {
			if down == http.MethodPost {
				posts++
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"id":42,"type":0,"is_seller":true,"is_taker":true,"escrow_locked":%t,"status":%d}`, locked, status)
			return
		}
		posts++
		var body map[string]string
		if r.Method != "POST" || r.URL.Path != "/api/order/" || r.URL.Query().Get("order_id") != "42" || json.NewDecoder(r.Body).Decode(&body) != nil || body["action"] != "confirm" || r.Header.Get("Authorization") == "" {
			t.Errorf("wrong confirmation request: %s %s", r.Method, r.URL)
		}
		if text, err := verifyActionSignature(id.PublicKeyArmored, body["signature"]); err != nil || text != "confirm:42:lake" {
			t.Errorf("release signature covers %q: %v", text, err)
		}
		_, _ = w.Write([]byte(`{"id":42,"type":0,"status":10}`))
	}))
	defer srv.Close()
	c := &Coordinator{Store: &memoryStore{}, Registry: map[string]string{"lake": srv.URL}, Token: func(context.Context, int64) (string, error) { return "original-robot", nil }, Dial: func(string, string) (OrderAPI, error) { return identityAPI{&fakeOrderAPI{}, id}, nil }}
	s := &Session{Request: TakeRequest{RequestID: 11, CoordinatorID: "lake", OrderID: "42", QuoteID: "q"}, Funded: true}
	if err := c.SnapshotIdentity(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Store.CreateRoboSatsSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	c.Dial = nil
	c.Token = nil
	c.Registry = nil
	calls := 0
	c.DialPinned = func(endpoint, token string) (OrderAPI, error) {
		calls++
		if endpoint != srv.URL || token != "original-robot" {
			t.Fatal("release changed identity")
		}
		return NewClient(Config{BaseURL: endpoint, AuthToken: token}), nil
	}
	for _, ref := range []string{"temple:42", "lake:43", "42"} {
		if _, err := c.ConfirmBoundFiat(ctx, 11, ref); !errors.Is(err, releaseerr.Refused) || calls != 0 {
			t.Fatalf("unbound release %s", ref)
		}
	}
	for _, status = range []int{StatusCancelled, StatusSendingFiat, StatusExpired, StatusSuccessfulTrade} {
		if _, err := c.ConfirmBoundFiat(ctx, 11, "lake:42"); !errors.Is(err, releaseerr.NotSent) || errors.Is(err, ErrAwaitingBuyerFiatSent) != (status == StatusSendingFiat) || errors.Is(err, releaseerr.Refused) == (status == StatusSendingFiat) || posts != 0 {
			t.Fatalf("unsafe release status=%d err=%v posts=%d", status, err, posts)
		}
	}
	status, locked = StatusFiatSent, false
	if _, err := c.ConfirmBoundFiat(ctx, 11, "lake:42"); !errors.Is(err, releaseerr.Refused) || posts != 0 {
		t.Fatal("unlocked escrow allowed release")
	}
	locked = true
	if _, err := c.ConfirmBoundFiat(ctx, 11, "lake:42"); err != nil || posts != 1 {
		t.Fatalf("pinned release: %v calls=%d", err, calls)
	}
	// Only a failure of the confirmation itself is ambiguous.
	down = http.MethodGet
	if _, err := c.ConfirmBoundFiat(ctx, 11, "lake:42"); !errors.Is(err, releaseerr.NotSent) || errors.Is(err, releaseerr.Refused) || posts != 1 {
		t.Fatalf("unreadable order: err=%v posts=%d, want NotSent without a refusal", err, posts)
	}
	down = http.MethodPost
	if _, err := c.ConfirmBoundFiat(ctx, 11, "lake:42"); err == nil || errors.Is(err, releaseerr.NotSent) || posts != 2 {
		t.Fatalf("failed confirmation: err=%v posts=%d, want an unmarked error", err, posts)
	}
}

func TestInspectPositionAndCheckBoundRelease(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	ctx := context.Background()
	id, err := NewIdentity("reconcile-robot-token")
	if err != nil {
		t.Fatal(err)
	}
	currentStatus := StatusFiatSent
	postCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			postCalls++
			http.Error(w, "must be read-only GET", http.StatusMethodNotAllowed)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":42,"type":0,"is_seller":true,"is_taker":true,"status":%d,"status_message":"status %d"}`, currentStatus, currentStatus)
	}))
	defer srv.Close()

	// Client.InspectPosition must return terminal statuses that GetPosition rejects.
	direct := NewClient(Config{BaseURL: srv.URL})
	for _, st := range []int{StatusCancelled, StatusExpired, StatusCollaborativeCancel, StatusFailedLightning, StatusMakerLostDispute, StatusTakerLostDispute} {
		currentStatus = st
		if _, err := direct.GetPosition(ctx, "42"); err == nil {
			t.Fatalf("GetPosition unexpectedly accepted terminal status %d", st)
		}
		pos, err := direct.InspectPosition(ctx, "42")
		if err != nil || pos == nil || pos.Status != st {
			t.Fatalf("InspectPosition(status=%d) = (%+v, %v)", st, pos, err)
		}
	}

	c := &Coordinator{
		Store:    &memoryStore{},
		Registry: map[string]string{"lake": srv.URL},
		Token:    func(context.Context, int64) (string, error) { return "reconcile-robot-token", nil },
		Dial:     func(string, string) (OrderAPI, error) { return identityAPI{&fakeOrderAPI{}, id}, nil },
	}
	s := &Session{Request: TakeRequest{RequestID: 15, CoordinatorID: "lake", OrderID: "42", QuoteID: "q"}, Funded: true}
	if err := c.SnapshotIdentity(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Store.CreateRoboSatsSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	c.Dial = nil
	c.Token = nil
	c.Registry = nil
	c.DialPinned = func(endpoint, token string) (OrderAPI, error) {
		return NewClient(Config{BaseURL: endpoint, AuthToken: token}), nil
	}

	for _, tc := range []struct {
		status   int
		released bool
	}{
		{StatusSendingFiat, false},
		{StatusFiatSent, false},
		{StatusInDispute, false},
		{StatusCancelled, false},
		{StatusSendingSats, true},
		{StatusSuccessfulTrade, true},
		{StatusFailedLightning, true},
	} {
		currentStatus = tc.status
		pos, released, err := c.CheckBoundRelease(ctx, 15, "lake:42")
		if err != nil {
			t.Fatalf("CheckBoundRelease(status=%d) err = %v", tc.status, err)
		}
		if released != tc.released || pos == nil || pos.Status != tc.status {
			t.Fatalf("CheckBoundRelease(status=%d) = (pos=%+v, released=%v), want released=%v", tc.status, pos, released, tc.released)
		}
	}
	for _, ref := range []string{"temple:42", "lake:43", "42"} {
		if _, released, err := c.CheckBoundRelease(ctx, 15, ref); err == nil || released {
			t.Fatalf("unbound reconciliation %s", ref)
		}
	}
	if _, released, err := c.CheckBoundRelease(ctx, 16, "lake:42"); err == nil || released {
		t.Fatal("reconciled another transaction's order")
	}
	if postCalls != 0 {
		t.Fatalf("CheckBoundRelease made %d non-GET requests", postCalls)
	}
}

package robosats

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	lnd "dexTakerController/internal/wallethub"
)

type memoryStore struct {
	mu   sync.Mutex
	data []byte
	id   int64
}

func (s *memoryStore) LockRoboSats(context.Context, uint64) (func(), error) { return func() {}, nil }
func (s *memoryStore) LoadRoboSatsSession(_ context.Context, id uint64) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		return nil, nil
	}
	var v Session
	if err := json.Unmarshal(s.data, &v); err != nil {
		return nil, err
	}
	if v.Request.RequestID != id {
		return nil, fmt.Errorf("id mismatch")
	}
	return &v, nil
}
func (s *memoryStore) CreateRoboSatsSession(_ context.Context, sess *Session) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.id++
	sess.ID = s.id
	if sess.Payments == nil {
		sess.Payments = map[string]*Payment{}
	}
	data, err := json.Marshal(sess)
	s.data = data
	return sess, err
}
func (s *memoryStore) SaveRoboSatsSession(_ context.Context, sess *Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(sess)
	s.data = data
	return err
}

type fakeWallet struct {
	decoded map[string]*lnd.DecodedInvoice
	status  map[string]string
	holds   []string
}

func (w *fakeWallet) DecodeInvoice(_ context.Context, invoice string) (*lnd.DecodedInvoice, error) {
	if d, ok := w.decoded[invoice]; ok {
		return d, nil
	}
	return nil, fmt.Errorf("unknown invoice")
}
func (w *fakeWallet) HoldPayment(_ context.Context, invoice, hash string, _ int64) (string, error) {
	w.holds = append(w.holds, invoice+":"+hash)
	if st, ok := w.status[hash]; ok {
		return st, nil
	}
	return "IN_FLIGHT", nil
}
func (w *fakeWallet) TrackHoldPayment(_ context.Context, hash string) (string, error) {
	if st, ok := w.status[hash]; ok {
		return st, nil
	}
	return "IN_FLIGHT", nil
}

type fakeOrderAPI struct {
	robot     Robot
	positions map[string]*Position
	takeBody  map[string]any
	chats     *ChatThread
}

func (a *fakeOrderAPI) GetRobot(context.Context) (Robot, error) { return a.robot, nil }
func (a *fakeOrderAPI) TakeOfferWithAmount(_ context.Context, id, amount string) (*Position, error) {
	a.takeBody = map[string]any{"id": id, "amount": amount}
	p := a.positions[id]
	if p == nil {
		return nil, fmt.Errorf("missing")
	}
	cp := *p
	cp.IsTaker = true
	cp.IsSeller = true
	cp.Status = StatusWaitingTakerBond
	a.positions[id] = &cp
	return &cp, nil
}
func (a *fakeOrderAPI) GetPosition(_ context.Context, id string) (*Position, error) {
	p := a.positions[id]
	if p == nil {
		return nil, fmt.Errorf("missing")
	}
	cp := *p
	return &cp, nil
}
func (a *fakeOrderAPI) GetChatMessages(context.Context, string) (*ChatThread, error) {
	return a.chats, nil
}
func (a *fakeOrderAPI) SendChatMessage(context.Context, string, string) error { return nil }
func (a *fakeOrderAPI) Identity() *Identity {
	return &Identity{PublicKeyArmored: "pub", EncPrivKeyArmored: "priv"}
}

func decoded(hash string, sat int64) *lnd.DecodedInvoice {
	return &lnd.DecodedInvoice{
		Destination:  strings.Repeat("a", 66),
		PaymentHash:  hash,
		NumSatoshis:  fmt.Sprintf("%d", sat),
		NumMSatoshis: fmt.Sprintf("%d", sat*1000),
		Timestamp:    fmt.Sprintf("%d", time.Now().Add(-time.Minute).Unix()),
		Expiry:       "3600",
	}
}

func TestCoordinatorPaysBondThenEscrowWithoutDuplicate(t *testing.T) {
	bondHash := hex.EncodeToString(bytesN(32, 1))
	escrowHash := hex.EncodeToString(bytesN(32, 2))
	api := &fakeOrderAPI{
		robot: map[string]any{"public_key": "pub", "encrypted_private_key": "priv"},
		positions: map[string]*Position{
			"42": {
				ID: "42", Type: TypeBuy, Status: StatusWaitingTakerBond, IsTaker: true, IsSeller: true,
				BondInvoice: "lnbc1bond", PaymentMethod: "SEPA", Amount: "100", Raw: json.RawMessage(`{"currency":2}`),
			},
		},
	}
	wallet := &fakeWallet{
		decoded: map[string]*lnd.DecodedInvoice{
			"lnbc1bond":   decoded(bondHash, 10_000),
			"lnbc1escrow": decoded(escrowHash, 90_000),
		},
		status: map[string]string{bondHash: "IN_FLIGHT", escrowHash: "IN_FLIGHT"},
	}
	store := &memoryStore{}
	steps := 0
	coord := &Coordinator{
		Enabled: true, Store: store, Wallet: wallet,
		Registry: map[string]string{"expats": "http://coord.test"},
		Dial:     func(string, string) (OrderAPI, error) { return api, nil },
		Token:    func(context.Context, int64) (string, error) { return "robot-token", nil },
		Sleep: func(ctx context.Context, _ time.Duration) error {
			steps++
			p := api.positions["42"]
			if steps == 1 {
				p.TakerLocked = true
				p.BondInvoice = ""
				p.Status = StatusWaitingSellerEscrow
				p.EscrowInvoice = "lnbc1escrow"
			}
			if steps == 2 {
				p.EscrowLocked = true
				p.Status = StatusSendingFiat
			}
			return nil
		},
	}
	req := TakeRequest{RequestID: 7, CoordinatorID: "expats", OrderID: "42", FiatAmount: "100.00", FiatCurrency: "EUR", PaymentMethod: "SEPA", MaxBondSat: 20_000, MaxEscrowSat: 100_000, RoutingFeeSat: 10, CredentialID: 3}
	got, err := coord.Take(context.Background(), req)
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	if !got.Funded || got.Phase != PhaseChatReady {
		t.Fatalf("result=%+v", got)
	}
	if len(wallet.holds) != 2 {
		t.Fatalf("holds=%v, want bond then escrow", wallet.holds)
	}
	got2, err := coord.Take(context.Background(), req)
	if err != nil {
		t.Fatalf("resume Take: %v", err)
	}
	if len(wallet.holds) != 2 {
		t.Fatalf("duplicate payment on resume: %v", wallet.holds)
	}
	if !got2.Funded {
		t.Fatal("resume lost funded state")
	}
}

func TestCoordinatorDoesNotRaiseEscrowCap(t *testing.T) {
	api := &fakeOrderAPI{
		robot: map[string]any{},
		positions: map[string]*Position{
			"9": {ID: "9", Type: TypeBuy, Status: StatusWaitingSellerEscrow, IsTaker: true, IsSeller: true, TakerLocked: true, EscrowInvoice: "lnbc1big", PaymentMethod: "SEPA", Amount: "100", Raw: json.RawMessage(`{"currency":2}`)},
		},
	}
	wallet := &fakeWallet{decoded: map[string]*lnd.DecodedInvoice{"lnbc1big": decoded(hex.EncodeToString(bytesN(32, 4)), 200_000)}}
	coord := &Coordinator{
		Enabled: true, Store: &memoryStore{}, Wallet: wallet,
		Registry: map[string]string{"expats": "http://coord.test"},
		Dial:     func(string, string) (OrderAPI, error) { return api, nil },
		Token:    func(context.Context, int64) (string, error) { return "token", nil },
		Sleep:    func(context.Context, time.Duration) error { return context.Canceled },
	}
	req := TakeRequest{RequestID: 1, CoordinatorID: "expats", OrderID: "9", FiatAmount: "100", FiatCurrency: "EUR", PaymentMethod: "SEPA", MaxBondSat: 20_000, MaxEscrowSat: 100_000, RoutingFeeSat: 10, CredentialID: 1}
	_, err := coord.Store.CreateRoboSatsSession(context.Background(), &Session{Request: req, Phase: PhaseBondLocked, Payments: map[string]*Payment{"bond": {Purpose: "bond", Hash: "bond", Submitted: true, Status: "IN_FLIGHT"}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = coord.Take(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "exceeds confirmed cap") {
		t.Fatalf("err=%v, want cap failure", err)
	}
	if len(wallet.holds) != 0 {
		t.Fatalf("paid over-cap escrow: %v", wallet.holds)
	}
}

func TestCoordinatorRejectsPeerTemplateAsOwn(t *testing.T) {
	template := "Please send 100 EUR\n\n[dexmm-payment-request:v1]"
	thread := &ChatThread{Messages: []ChatMessage{{Nick: "peer", Plaintext: template}}}
	if ownMessageContains(thread, template, "me") {
		t.Fatal("peer template treated as own")
	}
	own := &ChatThread{Messages: []ChatMessage{{Nick: "me", Plaintext: template, Own: true}}}
	if !ownMessageContains(own, template, "me") {
		t.Fatal("own template not recognized")
	}
}

func bytesN(n, fill byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = fill
	}
	return b
}
func TestAuditRoboTerms(t *testing.T) {
	wallet := &fakeWallet{decoded: map[string]*lnd.DecodedInvoice{"lnbc1bond": decoded(hex.EncodeToString(bytesN(32, 1)), 10000)}}
	api := &fakeOrderAPI{positions: map[string]*Position{"42": {ID: "42", Type: TypeBuy, Status: StatusWaitingTakerBond, IsTaker: true, IsSeller: true, UrNick: "alice", Amount: "10.00", PaymentMethod: "SEPA", Raw: json.RawMessage(`{"currency":2}`), BondInvoice: "lnbc1bond"}}}
	s := &Session{Request: TakeRequest{RequestID: 7, CoordinatorID: "expats", OrderID: "42", FiatAmount: "100.00", FiatCurrency: "EUR", PaymentMethod: "SEPA", MaxBondSat: 20000, MaxEscrowSat: 100000, QuoteID: "q", NodePubKey: strings.Repeat("a", 66), Terms: &NativeTerms{FiatAmount: "100.00", Currency: "EUR", PaymentMethod: "SEPA"}}, RobotNick: "alice", Phase: PhaseTaken, Payments: map[string]*Payment{}}
	c := &Coordinator{Enabled: true, Store: &memoryStore{}, Wallet: wallet, Sleep: func(context.Context, time.Duration) error { return context.Canceled }}
	err := c.advancePayments(t.Context(), s, api)
	if err == nil || s.Phase != PhaseNeedsReview || len(wallet.holds) > 0 {
		t.Fatalf("expected 100 SEPA, coordinator returned 10 SEPA, holds=%d (poll stopped by test: %v)", len(wallet.holds), err)
	}
}

func TestChangedRoboTermsAfterBond(t *testing.T) {
	for _, field := range []string{"currency", "missing currency", "method", "amount"} {
		t.Run(field, func(t *testing.T) {
			p := &Position{ID: "42", Type: TypeBuy, Status: StatusWaitingSellerEscrow, IsTaker: true, IsSeller: true, TakerLocked: true, UrNick: "alice", Amount: "100.0", PaymentMethod: "SEPA", Raw: json.RawMessage(`{"currency":2}`), EscrowInvoice: "lnbc1escrow"}
			req := TakeRequest{OrderID: "42", FiatAmount: "100.00", FiatCurrency: "EUR", PaymentMethod: "SEPA", MaxEscrowSat: 100000}
			if err := req.checkTakenTerms(p); err != nil {
				t.Fatal(err)
			}
			switch field {
			case "currency":
				p.Raw = json.RawMessage(`{"currency":1}`)
			case "missing currency":
				p.Raw = nil
			case "method":
				p.PaymentMethod = "Wise"
			case "amount":
				p.Amount = "99.99"
			}
			wallet := &fakeWallet{}
			c := &Coordinator{Store: &memoryStore{}, Wallet: wallet}
			s := &Session{Request: req, RobotNick: "alice", Phase: PhaseBondLocked, Payments: map[string]*Payment{"bond": {Hash: "bond", Attempted: true, Status: "requested"}}}
			err := c.advancePayments(t.Context(), s, &fakeOrderAPI{positions: map[string]*Position{"42": p}})
			if err == nil || s.Phase != PhaseNeedsReview || len(wallet.holds) > 0 || s.Payments["bond"].Status != "IN_FLIGHT" {
				t.Fatalf("changed sale: %v, phase %s", err, s.Phase)
			}
		})
	}
}

func TestBondGuardReconcilesBeforeBlockingNewSpend(t *testing.T) {
	wallet := &fakeWallet{status: map[string]string{"h": "NOT_FOUND"}}
	c := &Coordinator{Store: &memoryStore{}, Wallet: wallet}
	p := &Payment{Purpose: "bond", Hash: "h", Attempted: true, Status: "requested"}
	s := &Session{Payments: map[string]*Payment{"bond": p}}
	ctx := WithBondGuard(t.Context(), func(context.Context) error { return context.Canceled })
	if err := c.submitPending(ctx, s); err != context.Canceled || len(wallet.holds) != 0 {
		t.Fatal("paused bond was submitted")
	}
	wallet.status["h"] = "IN_FLIGHT"
	if err := c.submitPending(ctx, s); err != nil || !p.Submitted || len(wallet.holds) != 0 {
		t.Fatal("existing bond was not reconciled while paused")
	}
}

func TestBondGuardRechecksAfterAttemptIsSaved(t *testing.T) {
	wallet := &fakeWallet{}
	store := &memoryStore{}
	c := &Coordinator{Store: store, Wallet: wallet}
	p := &Payment{Purpose: "bond", Hash: "h", Status: "requested"}
	s := &Session{Payments: map[string]*Payment{"bond": p}}
	ctx := WithBondGuard(t.Context(), func(context.Context) error {
		if len(store.data) > 0 {
			return context.DeadlineExceeded
		}
		return nil
	})
	if err := c.submitPending(ctx, s); err != context.DeadlineExceeded || !p.Attempted || p.Submitted || len(wallet.holds) != 0 {
		t.Fatalf("late guard failed: err=%v payment=%+v holds=%v", err, p, wallet.holds)
	}
}

func TestBondGuardBlocksNewTakeAfterIntentWrite(t *testing.T) {
	api := &fakeOrderAPI{}
	store := &memoryStore{}
	c := &Coordinator{Store: store}
	s := &Session{Phase: PhaseCreated}
	ctx := WithBondGuard(t.Context(), func(ctx context.Context) error {
		saved, err := store.LoadRoboSatsSession(ctx, 0)
		if err != nil || saved == nil || saved.Phase != PhaseTaking {
			t.Fatalf("missing take intent at final check: session=%+v err=%v", saved, err)
		}
		return context.DeadlineExceeded
	})
	if err := c.takeOrder(ctx, s, api); err != context.DeadlineExceeded || s.Phase != PhaseCreated || api.takeBody != nil {
		t.Fatalf("late guard failed: err=%v phase=%s take=%v", err, s.Phase, api.takeBody)
	}
	if saved, err := store.LoadRoboSatsSession(ctx, 0); err != nil || saved == nil || saved.Phase != PhaseCreated {
		t.Fatalf("unsent take left an ambiguous intent: session=%+v err=%v", saved, err)
	}
}

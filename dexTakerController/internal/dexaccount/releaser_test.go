package dexaccount

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
)

// TestReleaseDispatchErrors covers the venue-dispatch guard rails without touching the
// network: missing contract id, unsupported venues (peachbitcoin has no client), and
// unconfigured clients.
func TestReleaseDispatchErrors(t *testing.T) {
	r := NewReleaser(nil, nil, nil, nil, HodlHodlEscrowConfig{})
	ctx := context.Background()

	cases := []struct {
		name     string
		in       ReleaseInput
		wantSnip string
	}{
		{"empty contract id", ReleaseInput{Exchange: "hodlhodl"}, "contract_id is required"},
		{"bisq2 nil client", ReleaseInput{Exchange: "bisq2", ContractID: "x"}, "not configured"},
		{"peach nil client", ReleaseInput{Exchange: "peachbitcoin", ContractID: "x"}, "not configured"},
		{"unknown venue", ReleaseInput{Exchange: "nope", ContractID: "x"}, "not supported"},
		{"hodlhodl nil client", ReleaseInput{Exchange: "hodlhodl", ContractID: "x"}, "not configured"},
		{"bisq nil client", ReleaseInput{Exchange: "bisq", ContractID: "x"}, "not configured"},
		{"robosats nil client", ReleaseInput{Exchange: "robosats", ContractID: "x"}, "not configured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.Release(ctx, tc.in)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantSnip) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSnip)
			}
		})
	}
}

// TestReleaseHodlHodlRequiresEscrowSecrets confirms a configured HodlHodl client still
// refuses to release without the escrow seed/password — and does so before any network
// call (the secrets check precedes GetContract).
func TestReleaseHodlHodlRequiresEscrowSecrets(t *testing.T) {
	r := NewReleaser(nil, nil, hodlhodl.NewClient("", "k"), nil, HodlHodlEscrowConfig{})
	_, err := r.Release(context.Background(), ReleaseInput{Exchange: "hodlhodl", ContractID: "C1"})
	if err == nil || !strings.Contains(err.Error(), "escrow seed/payment password not configured") {
		t.Fatalf("want escrow-not-configured error, got %v", err)
	}
}

func TestSecurityDepositReturnVenueSemantics(t *testing.T) {
	r := NewReleaser(nil, nil, nil, nil, HodlHodlEscrowConfig{})
	ctx := context.Background()

	robo, err := r.ReturnSecurityDeposit(ctx, SecurityDepositReturnInput{Exchange: "robosats", ContractID: "R1"})
	if err != nil || robo.Method != "robosats_automatic_bond_unlock" || robo.TxID != "" {
		t.Fatalf("RoboSats return = %+v, %v", robo, err)
	}
	hodl, err := r.ReturnSecurityDeposit(ctx, SecurityDepositReturnInput{Exchange: "hodlhodl", ContractID: "H1"})
	if err != nil || hodl.Method != "not_required" {
		t.Fatalf("HodlHodl return = %+v, %v", hodl, err)
	}
	peachRet, err := r.ReturnSecurityDeposit(ctx, SecurityDepositReturnInput{Exchange: "peachbitcoin", ContractID: "P1"})
	if err != nil || peachRet.Method != "not_required" {
		t.Fatalf("Peach return = %+v, %v", peachRet, err)
	}
	if _, err := r.ReturnSecurityDeposit(ctx, SecurityDepositReturnInput{Exchange: "bisq", ContractID: "B1", PoolAddress: "bc1qpool", Memo: "memo"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("Bisq without client error = %v", err)
	}
}

type fakeRoboReconcileStore struct{ session *robosats.Session }

func (s *fakeRoboReconcileStore) LockRoboSats(context.Context, uint64) (func(), error) {
	return func() {}, nil
}
func (s *fakeRoboReconcileStore) LoadRoboSatsSession(context.Context, uint64) (*robosats.Session, error) {
	return s.session, nil
}
func (s *fakeRoboReconcileStore) CreateRoboSatsSession(_ context.Context, sess *robosats.Session) (*robosats.Session, error) {
	s.session = sess
	return sess, nil
}
func (s *fakeRoboReconcileStore) SaveRoboSatsSession(_ context.Context, sess *robosats.Session) error {
	s.session = sess
	return nil
}

func TestReconcileReleaseRoboSats(t *testing.T) {
	t.Setenv("APP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	ctx := context.Background()
	id, err := robosats.NewIdentity("releaser-reconcile-robot")
	if err != nil {
		t.Fatal(err)
	}
	status := robosats.StatusFiatSent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/robot/":
			_, _ = fmt.Fprintf(w, `{"public_key":%q,"encrypted_private_key":%q}`, id.PublicKeyArmored, id.EncPrivKeyArmored)
		case "/api/order/":
			_, _ = fmt.Fprintf(w, `{"id":42,"type":0,"is_seller":true,"is_taker":true,"status":%d}`, status)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	coord := &robosats.Coordinator{
		Store:    &fakeRoboReconcileStore{},
		Registry: map[string]string{"lake": srv.URL},
		Token:    func(context.Context, int64) (string, error) { return "releaser-reconcile-robot", nil },
		Dial: func(string, string) (robosats.OrderAPI, error) {
			return robosats.NewClient(robosats.Config{BaseURL: srv.URL, AuthToken: "releaser-reconcile-robot"}), nil
		},
		DialPinned: func(endpoint, token string) (robosats.OrderAPI, error) {
			return robosats.NewClient(robosats.Config{BaseURL: endpoint, AuthToken: token}), nil
		},
	}
	s := &robosats.Session{
		Request: robosats.TakeRequest{RequestID: 77, CoordinatorID: "lake", OrderID: "42", QuoteID: "q"},
		Funded:  true,
	}
	if err := coord.SnapshotIdentity(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Store.CreateRoboSatsSession(ctx, s); err != nil {
		t.Fatal(err)
	}

	r := NewReleaser(nil, nil, nil, coord, HodlHodlEscrowConfig{})

	// StatusFiatSent is not released yet -> ReconcileRelease must refuse.
	if res, err := r.ReconcileRelease(ctx, ReleaseInput{RequestID: 77, Exchange: "robosats", ContractID: "lake:42"}); err == nil || res != nil {
		t.Fatalf("expected no verified payout for FiatSent, got res=%+v err=%v", res, err)
	}

	// StatusSuccessfulTrade proves release -> returns Verified: true.
	status = robosats.StatusSuccessfulTrade
	res, err := r.ReconcileRelease(ctx, ReleaseInput{RequestID: 77, Exchange: "robosats", ContractID: "lake:42"})
	if err != nil || !res.HasVerifiedPayout() {
		t.Fatalf("ReconcileRelease(SuccessfulTrade) = (%+v, %v)", res, err)
	}
}

type rawBytesCodec struct{}

func (rawBytesCodec) Marshal(v any) ([]byte, error) { return v.([]byte), nil }
func (rawBytesCodec) Unmarshal(b []byte, v any) error {
	*(v.(*[]byte)) = append([]byte(nil), b...)
	return nil
}
func (rawBytesCodec) Name() string { return "proto" }

func encodeBisqGetTradeReply(tradeID, disputeState, payoutTxID string, hasFailed, payoutPublished, buyerSent bool) []byte {
	var trade []byte
	if tradeID != "" {
		trade = protowire.AppendTag(trade, 2, protowire.BytesType)
		trade = protowire.AppendString(trade, tradeID)
	}
	if payoutTxID != "" {
		trade = protowire.AppendTag(trade, 11, protowire.BytesType)
		trade = protowire.AppendString(trade, payoutTxID)
	}
	if buyerSent {
		trade = protowire.AppendTag(trade, 20, protowire.VarintType)
		trade = protowire.AppendVarint(trade, 1)
	}
	if payoutPublished {
		trade = protowire.AppendTag(trade, 22, protowire.VarintType)
		trade = protowire.AppendVarint(trade, 1)
	}
	if hasFailed {
		trade = protowire.AppendTag(trade, 30, protowire.VarintType)
		trade = protowire.AppendVarint(trade, 1)
	}
	if disputeState != "" {
		trade = protowire.AppendTag(trade, 34, protowire.BytesType)
		trade = protowire.AppendString(trade, disputeState)
	}
	var reply []byte
	reply = protowire.AppendTag(reply, 1, protowire.BytesType)
	reply = protowire.AppendBytes(reply, trade)
	return reply
}

func TestReleaseBisqRefusesDisputeAndFailedTrade(t *testing.T) {
	var (
		buyerSent       bool
		disputeState    string
		hasFailed       bool
		payoutPublished bool
		payoutTxID      string
		confirmCalls    int
	)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.ForceServerCodec(rawBytesCodec{}), grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		var req []byte
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		switch method {
		case "/io.bisq.protobuffer.Trades/GetTrade":
			return stream.SendMsg(encodeBisqGetTradeReply("trade-1", disputeState, payoutTxID, hasFailed, payoutPublished, buyerSent))
		case "/io.bisq.protobuffer.Trades/ConfirmPaymentReceived":
			confirmCalls++
			payoutPublished = true
			payoutTxID = "payout-txid-1"
			return stream.SendMsg([]byte(nil))
		default:
			return fmt.Errorf("unexpected method %s", method)
		}
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	r := NewReleaser(nil, bisq.NewClient(lis.Addr().String(), "pw"), nil, nil, HodlHodlEscrowConfig{})
	ctx := context.Background()

	// 1. Disputed trade must refuse release before calling ConfirmPaymentReceived.
	disputeState = "MEDIATION_REQUESTED"
	if _, err := r.Release(ctx, ReleaseInput{Exchange: "bisq", ContractID: "trade-1"}); err == nil || !strings.Contains(err.Error(), "in dispute") {
		t.Fatalf("disputed Bisq release err = %v, want in dispute refusal", err)
	}
	if confirmCalls != 0 {
		t.Fatalf("ConfirmPaymentReceived called %d times on disputed trade", confirmCalls)
	}

	// 2. Failed trade must refuse release.
	disputeState = "NO_DISPUTE"
	hasFailed = true
	if _, err := r.Release(ctx, ReleaseInput{Exchange: "bisq", ContractID: "trade-1"}); err == nil || !strings.Contains(err.Error(), "failed trade") {
		t.Fatalf("failed Bisq release err = %v", err)
	}
	if confirmCalls != 0 {
		t.Fatalf("ConfirmPaymentReceived called %d times on failed trade", confirmCalls)
	}

	// 3. Clean trade proceeds to ConfirmPaymentReceived and returns payout txid.
	hasFailed = false
	if _, err := r.Release(ctx, ReleaseInput{Exchange: "bisq", ContractID: "trade-1"}); !errors.Is(err, ErrBisqAwaitingBuyerPaymentStarted) || confirmCalls != 0 {
		t.Fatalf("missing buyer signal allowed release: %v calls=%d", err, confirmCalls)
	}
	buyerSent = true
	res, err := r.Release(ctx, ReleaseInput{Exchange: "bisq", ContractID: "trade-1"})
	if err != nil || res.ReleaseTxID != "payout-txid-1" || confirmCalls != 1 {
		t.Fatalf("clean Bisq release = (%+v, %v) confirmCalls=%d", res, err, confirmCalls)
	}

	// 4. Already-published payout returns idempotently without re-calling ConfirmPaymentReceived.
	res, err = r.Release(ctx, ReleaseInput{Exchange: "bisq", ContractID: "trade-1"})
	if err != nil || res.ReleaseTxID != "payout-txid-1" || confirmCalls != 1 {
		t.Fatalf("idempotent Bisq release = (%+v, %v) confirmCalls=%d", res, err, confirmCalls)
	}
}

type escrowObserver struct {
	robosats.Wallet
	status string
}

func (w *escrowObserver) TrackHoldPayment(_ context.Context, hash string) (string, error) {
	if hash != "escrow-hash" {
		return "", errors.New("wrong hash")
	}
	return w.status, nil
}
func TestRoboSatsReturnRequiresFailedPreviouslyLockedPayment(t *testing.T) {
	w := &escrowObserver{}
	pay := &robosats.Payment{Purpose: "escrow", Submitted: true, Hash: "escrow-hash", AmountSat: 1000, Status: "IN_FLIGHT"}
	s := &robosats.Session{Request: robosats.TakeRequest{RequestID: 42, CoordinatorID: "lake", OrderID: "123"}, Funded: true, Payments: map[string]*robosats.Payment{"escrow": pay}}
	resolver := &PaymentResolver{roboCoordinator: &robosats.Coordinator{Wallet: w, Store: &fakeRoboReconcileStore{session: s}}}
	check := func() error {
		return resolver.RoboSatsEscrowReturned(context.Background(), 42, "lake:123", "escrow-hash", 1000)
	}
	for _, w.status = range []string{"NOT_FOUND", "IN_FLIGHT", "SUCCEEDED", "FAILED"} {
		if err := check(); (err == nil) != (w.status == "FAILED") {
			t.Fatalf("status=%s err=%v", w.status, err)
		}
	}
	pay.Status = "SUCCEEDED"
	if check() == nil {
		t.Fatal("already settled escrow treated as a refund")
	}
	pay.Status = "IN_FLIGHT"
	pay.AmountSat++
	if check() == nil {
		t.Fatal("different amount treated as the same payment")
	}
	pay.AmountSat--
	s.Request.OrderID = "124"
	if check() == nil {
		t.Fatal("unrelated funded order accepted")
	}
}

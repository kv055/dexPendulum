package dexaccount

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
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
		{"unsupported peach", ReleaseInput{Exchange: "peachbitcoin", ContractID: "x"}, "not supported"},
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
			_, _ = fmt.Fprintf(w, `{"id":42,"type":0,"status":%d}`, status)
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

package swap

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	boltz "github.com/BoltzExchange/boltz-client/v2/pkg/boltz"
)

func TestExecuteFundsLockupAtQuotedLiveRate(t *testing.T) {
	q := Quote{LightningOutputSat: 1000, LockupAmountSat: 1030, ServiceFeeSat: 20, MinerFeeSat: 10, FundingTxFeeSat: 7 * LockupTxVBytes, FundingSatPerVByte: 7}
	p := &fakeProvider{quote: &q}
	w := &fakeWallet{}
	c := Coordinator{Provider: p, Wallet: w, Store: &fakeStore{}, Sealer: fakeSealer{}, MaxFeeSat: 10_000, MaxFeePPM: 2_000_000, SatPerVByte: 2, PollInterval: time.Millisecond, timeOut: time.Second}
	if _, err := c.Execute(context.Background(), "r1", 2, 1000, 2000, 1000, 2000, 10_000); err != nil {
		t.Fatal(err)
	}
	if w.lastRate != 7 {
		t.Fatalf("lockup broadcast at %d sat/vB; want the quoted 7", w.lastRate)
	}
}

func TestFailedRefundStaysPendingAndRecoveryRetriesIt(t *testing.T) {
	p := &fakeProvider{statuses: []RemoteStatus{{Failed: true, Refundable: true}}, refundErr: errors.New("cooperative refund refused")}
	s := &fakeStore{}
	c := &Coordinator{Provider: p, Wallet: &fakeWallet{}, Store: s, Sealer: fakeSealer{}, MaxFeeSat: 100, MaxFeePPM: 50000, PollInterval: time.Millisecond, timeOut: time.Second}
	rec, err := c.Execute(context.Background(), "r1", 2, 1000, 2000, 1000, 2000, 2000)
	var execErr *ExecutionError
	if !errors.As(err, &execErr) || !execErr.FundsMayHaveMoved {
		t.Fatalf("want funds-may-have-moved error, got %v", err)
	}
	if s.rows[rec.ID].State != StateRefundPending {
		t.Fatalf("state=%s; want refund_pending", s.rows[rec.ID].State)
	}
	// The next background pass retries and succeeds.
	p.refundErr = nil
	p.statuses = []RemoteStatus{{Failed: true, Refundable: true}}
	s.incomplete = []Record{{ID: rec.ID, ReservationID: "r1", State: StateRefundPending}}
	if err := c.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.rows[rec.ID].State != StateRefunded || s.released == 0 {
		t.Fatalf("state=%s released=%d; want refunded and reservation released", s.rows[rec.ID].State, s.released)
	}
}

func TestRecoveryContinuesPastFailingSwapAndFinalizesSettled(t *testing.T) {
	p := &fakeProvider{statuses: []RemoteStatus{{Failed: true, Refundable: true}, {Settled: true}}, refundErr: errors.New("boom")}
	s := &fakeStore{incomplete: []Record{
		{ID: "bad", State: StateFunded},
		{ID: "good", ReservationID: "r2", State: StateFunded},
	}}
	c := &Coordinator{Provider: p, Store: s}
	err := c.Recover(context.Background())
	if err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("want error naming the failing swap, got %v", err)
	}
	if s.rows["good"].State != StateSettled || s.finalized != 1 {
		t.Fatalf("second swap not processed: state=%s finalized=%d", s.rows["good"].State, s.finalized)
	}
}

func TestRecoverySkipsSwapDrivenByExecute(t *testing.T) {
	p := &fakeProvider{}
	s := &fakeStore{incomplete: []Record{{ID: "live", State: StateFunded}}}
	c := &Coordinator{Provider: p, Store: s}
	c.claim("live")
	if err := c.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.statusCalls != 0 {
		t.Fatalf("recovery polled a swap Execute owns (%d calls)", p.statusCalls)
	}
}

func TestExecutePendingSettlementResumesWithoutDuplicateBroadcast(t *testing.T) {
	p := &fakeProvider{statuses: []RemoteStatus{{State: "transaction.mempool"}, {State: "transaction.mempool"}}}
	w := &fakeWallet{}
	s := &fakeStore{}
	c := Coordinator{Provider: p, Wallet: w, Store: s, Sealer: fakeSealer{}, MaxFeeSat: 100, MaxFeePPM: 50000, PollInterval: 20 * time.Millisecond, timeOut: time.Second}

	shortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	rec, err := c.Execute(shortCtx, "relay-trade-9", 9, 1000, 2000, 1000, 2000, 2000)
	var execErr *ExecutionError
	if !errors.As(err, &execErr) || !execErr.IsPending() {
		t.Fatalf("expected pending settlement error on short pass timeout, got %v", err)
	}
	if rec.State != StateFunded || w.calls != 1 {
		t.Fatalf("rec=%+v walletCalls=%d", rec, w.calls)
	}

	// Simulate next worker pass: store reports the funded swap as incomplete,
	// provider now reports settled -> Execute resumes without broadcasting again.
	s.incomplete = []Record{rec}
	p.statuses = []RemoteStatus{{Settled: true}}
	settled, err := c.Execute(context.Background(), "relay-trade-9", 9, 1000, 2000, 1000, 2000, 2000)
	if err != nil {
		t.Fatalf("resume Execute failed: %v", err)
	}
	if settled.State != StateSettled || w.calls != 1 || s.finalized != 1 {
		t.Fatalf("settled=%+v walletCalls=%d finalized=%d", settled, w.calls, s.finalized)
	}
}

func TestBoltzRefundedStatusIsNotTrustedAsOurRefund(t *testing.T) {
	p := &fakeProvider{statuses: []RemoteStatus{{State: "transaction.refunded", Failed: true, Refundable: false}}}
	s := &fakeStore{incomplete: []Record{{ID: "x", State: StateFunded}}}
	c := &Coordinator{Provider: p, Store: s}
	if err := c.Recover(context.Background()); err == nil {
		t.Fatal("want an error asking for manual verification")
	}
	if s.rows["x"].State != StateRefundPending || p.refunds != 0 {
		t.Fatalf("state=%s refunds=%d", s.rows["x"].State, p.refunds)
	}
}

func TestStuckSwapsAlertOnceAndNeedsReviewIsNeverActedOn(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	p := &fakeProvider{statuses: []RemoteStatus{{State: "pending"}, {State: "pending"}}}
	s := &fakeStore{incomplete: []Record{
		{ID: "review", State: StateNeedsReview, CreatedAt: old},
		{ID: "slow", State: StateFunded, CreatedAt: old},
		{ID: "fresh", State: StateFunded, CreatedAt: time.Now()},
	}}
	var alerts []string
	c := &Coordinator{Provider: p, Store: s, OnStuck: func(_ context.Context, rec Record, _ time.Duration) { alerts = append(alerts, rec.ID) }}
	for i := 0; i < 2; i++ {
		_ = c.Recover(context.Background())
	}
	if strings.Join(alerts, ",") != "review,slow" {
		t.Fatalf("alerts=%v; want review and slow once each", alerts)
	}
	if p.statusCalls != 4 { // slow+fresh, twice; never review
		t.Fatalf("status calls=%d; needs_review must not be polled", p.statusCalls)
	}
}

func boltzPairsServer(t *testing.T) *boltz.Api {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/swap/submarine" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"BTC":{"BTC":{"hash":"h","rate":1,"limits":{"maximal":25000000,"minimal":25000,"maximalZeroConf":0},"fees":{"percentage":0.2,"minerFees":151}}}}`))
	}))
	t.Cleanup(srv.Close)
	return &boltz.Api{URL: srv.URL}
}

func TestQuotePricesLockupAtLiveFeeRate(t *testing.T) {
	src := BoltzQuoteSource{API: boltzPairsServer(t), FeeRate: func(context.Context) (int64, error) { return 12, nil }}
	q, err := src.Quote(context.Background(), 50_000)
	if err != nil {
		t.Fatal(err)
	}
	if q.FundingSatPerVByte != 12 || q.FundingTxFeeSat != 12*LockupTxVBytes || q.LockupAmountSat != 50_251 {
		t.Fatalf("quote=%+v", q)
	}
}

func TestQuoteFailsClosedOnBadFeeEstimate(t *testing.T) {
	api := boltzPairsServer(t)
	for name, rate := range map[string]FeeRateSource{
		"error":  func(context.Context) (int64, error) { return 0, errors.New("lnd down") },
		"absurd": func(context.Context) (int64, error) { return MaxSatPerVByte + 1, nil },
	} {
		if _, err := (BoltzQuoteSource{API: api, FeeRate: rate}).Quote(context.Background(), 50_000); err == nil {
			t.Fatalf("%s: quote must fail closed", name)
		}
	}
	q, err := (BoltzQuoteSource{API: api}).Quote(context.Background(), 50_000)
	if err != nil || q.FundingSatPerVByte != DefaultSatPerVByte {
		t.Fatalf("preview without estimator: q=%+v err=%v", q, err)
	}
}

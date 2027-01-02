package swap

import (
	"context"
	lnd "dexTakerController/internal/wallethub"
	"errors"
	"testing"
	"time"
)

type fakeProvider struct {
	statuses         []RemoteStatus
	creates, refunds int
	refundErr        error
	statusCalls      int
	quote            *Quote
}

func (f *fakeProvider) Quote(context.Context, int64) (Quote, error) {
	if f.quote != nil {
		q := *f.quote
		q.ExpiresAt = time.Now().Add(time.Minute)
		return q, nil
	}
	return Quote{LightningOutputSat: 1000, LockupAmountSat: 1030, ServiceFeeSat: 20, MinerFeeSat: 10, FundingTxFeeSat: 10, ExpiresAt: time.Now().Add(time.Minute)}, nil
}
func (f *fakeProvider) Create(context.Context, Quote) (Prepared, error) {
	f.creates++
	return Prepared{ID: "swap-1", LockupAddress: "bc1qlock", InvoiceHash: "hash", RescueMaterial: "secret"}, nil
}
func (f *fakeProvider) Status(context.Context, string) (RemoteStatus, error) {
	f.statusCalls++
	if len(f.statuses) == 0 {
		return RemoteStatus{Settled: true}, nil
	}
	s := f.statuses[0]
	f.statuses = f.statuses[1:]
	return s, nil
}
func (f *fakeProvider) Refund(context.Context, string) error {
	f.refunds++
	return f.refundErr
}

type fakeWallet struct {
	calls      int
	lastRate   int64
	fee, cap   uint64
	released   int
	publishErr error
}

func (w *fakeWallet) PrepareFunding(_ context.Context, address string, amount, cap, rate uint64, _ time.Time) (*lnd.PreparedFunding, error) {
	w.lastRate = int64(rate)
	w.cap = cap
	fee := w.fee
	if fee == 0 {
		fee = cap
	}
	return &lnd.PreparedFunding{Address: address, AmountSats: amount, FeeSats: fee, TxID: "tx-1", RawTx: "signed"}, nil
}
func (w *fakeWallet) PublishPreparedFundingWithLabel(context.Context, lnd.PreparedFunding, string, time.Time) error {
	w.calls++
	return w.publishErr
}
func (w *fakeWallet) ReleasePreparedFunding(context.Context, lnd.PreparedFunding) { w.released++ }

type fakeSealer struct{}

func (fakeSealer) Seal(v string) ([]byte, error) { return []byte("sealed:" + v), nil }

type fakeStore struct {
	rows       map[string]Record
	incomplete []Record
	funded     int
	reserved   bool
	finalized  int
	released   int
}

func (s *fakeStore) Reserve(context.Context, string, uint, int64, int64, int64, int64, int64, int64, time.Time) error {
	s.reserved = true
	return nil
}
func (s *fakeStore) ReleaseReservation(context.Context, string) error {
	s.reserved = false
	s.released++
	return nil
}
func (s *fakeStore) FinalizeReservation(context.Context, string, time.Time) error {
	s.finalized++
	return nil
}
func (s *fakeStore) Create(_ context.Context, r Record, _ []byte) error {
	if s.rows == nil {
		s.rows = map[string]Record{}
	}
	s.rows[r.ID] = r
	return nil
}
func (s *fakeStore) MarkFundingPending(context.Context, string, string) error { return nil }
func (s *fakeStore) MarkFunded(_ context.Context, id, tx string) error {
	s.funded++
	r := s.rows[id]
	r.LockupTxID = tx
	s.rows[id] = r
	return nil
}
func (s *fakeStore) SetState(_ context.Context, id, state string) error {
	if s.rows == nil {
		s.rows = map[string]Record{}
	}
	r := s.rows[id]
	r.State = state
	s.rows[id] = r
	return nil
}
func (s *fakeStore) Incomplete(context.Context) ([]Record, error) { return s.incomplete, nil }

func TestCoordinatorFundsExactlyOnceAndWaitsForSettlement(t *testing.T) {
	p := &fakeProvider{statuses: []RemoteStatus{{State: "pending"}, {Settled: true}}}
	w := &fakeWallet{}
	s := &fakeStore{}
	c := Coordinator{Provider: p, Wallet: w, Store: s, Sealer: fakeSealer{}, MaxFeeSat: 100, MaxFeePPM: 50000, PollInterval: time.Millisecond, timeOut: time.Second}
	r, err := c.Execute(context.Background(), "r1", 2, 1000, 2000, 1000, 2000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateSettled || w.calls != 1 || s.funded != 1 || !s.reserved {
		t.Fatalf("record=%+v calls=%d funded=%d reserved=%v", r, w.calls, s.funded, s.reserved)
	}
}
func TestCoordinatorCooperativeRefundOnFundedFailure(t *testing.T) {
	p := &fakeProvider{statuses: []RemoteStatus{{Failed: true, Refundable: true}}}
	s := &fakeStore{}
	c := Coordinator{Provider: p, Wallet: &fakeWallet{}, Store: s, Sealer: fakeSealer{}, MaxFeeSat: 100, MaxFeePPM: 50000}
	r, err := c.Execute(context.Background(), "r1", 2, 1000, 2000, 1000, 2000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateRefunded || p.refunds != 1 {
		t.Fatalf("record=%+v refunds=%d", r, p.refunds)
	}
}
func TestRecoveryNeverCreatesOrFunds(t *testing.T) {
	p := &fakeProvider{statuses: []RemoteStatus{{Settled: true}}}
	w := &fakeWallet{}
	s := &fakeStore{rows: map[string]Record{}, incomplete: []Record{{ID: "existing", State: StateFunded}}}
	c := Coordinator{Provider: p, Wallet: w, Store: s, Sealer: fakeSealer{}}
	if err := c.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.creates != 0 || w.calls != 0 {
		t.Fatalf("recovery created=%d funded=%d", p.creates, w.calls)
	}
}

type failedFundingStore struct {
	*fakeStore
	lookupErr, claimErr error
}

func (s failedFundingStore) Incomplete(context.Context) ([]Record, error) {
	return s.incomplete, s.lookupErr
}
func (s failedFundingStore) MarkFundingPending(context.Context, string, string) error {
	return s.claimErr
}

func TestSwapUncertainFundingNeverBroadcastsOrReleases(t *testing.T) {
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		stage               string
		lookupErr, claimErr error
	}{{"lookup", failure, nil}, {"funding_claim", nil, failure}} {
		t.Run(tc.stage, func(t *testing.T) {
			p, w := &fakeProvider{}, &fakeWallet{}
			s := failedFundingStore{&fakeStore{reserved: true}, tc.lookupErr, tc.claimErr}
			c := Coordinator{Provider: p, Wallet: w, Store: s, Sealer: fakeSealer{}, MaxFeeSat: 100, MaxFeePPM: 50000}
			_, err := c.Execute(t.Context(), "relay-trade-9", 9, 1000, 2000, 1000, 2000, 2000)
			var execErr *ExecutionError
			if !errors.Is(err, failure) || !errors.As(err, &execErr) || execErr.Stage != tc.stage || !execErr.FundsMayHaveMoved || w.calls != 0 || s.released != 0 || (tc.lookupErr != nil && p.creates != 0) {
				t.Fatalf("unsafe %s: err=%v wallet=%d releases=%d creates=%d", tc.stage, err, w.calls, s.released, p.creates)
			}
		})
	}
}

// shutdownWallet cancels the caller while the lockup is being published.
type shutdownWallet struct {
	*fakeWallet
	cancel context.CancelFunc
}

func (w shutdownWallet) PublishPreparedFundingWithLabel(ctx context.Context, f lnd.PreparedFunding, label string, expires time.Time) error {
	w.cancel()
	return w.fakeWallet.PublishPreparedFundingWithLabel(ctx, f, label, expires)
}

// contextStore refuses writes on a finished context, as a database does.
type contextStore struct{ *fakeStore }

func (s contextStore) MarkFunded(ctx context.Context, id, tx string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, bounded := ctx.Deadline(); !bounded {
		return errors.New("receipt write has no deadline")
	}
	return s.fakeStore.MarkFunded(ctx, id, tx)
}

func (s contextStore) SetState(ctx context.Context, id, state string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.fakeStore.SetState(ctx, id, state)
}

func TestShutdownDuringLockupStillRecordsIt(t *testing.T) {
	for _, publishErr := range []error{nil, errors.New("connection lost")} {
		ctx, cancel := context.WithCancel(t.Context())
		s := &fakeStore{}
		w := shutdownWallet{&fakeWallet{publishErr: publishErr}, cancel}
		c := Coordinator{Provider: &fakeProvider{}, Wallet: w, Store: contextStore{s}, Sealer: fakeSealer{}, MaxFeeSat: 100, MaxFeePPM: 50000, PollInterval: time.Millisecond, timeOut: time.Second}
		_, _ = c.Execute(ctx, "r1", 2, 1000, 2000, 1000, 2000, 2000)
		cancel()
		if publishErr == nil && (s.funded != 1 || s.rows["swap-1"].LockupTxID != "tx-1") {
			t.Fatalf("published lockup was not recorded: %+v", s.rows)
		}
		if publishErr != nil && s.rows["swap-1"].State != StateNeedsReview {
			t.Fatalf("uncertain lockup was not parked for review: %+v", s.rows)
		}
	}
}

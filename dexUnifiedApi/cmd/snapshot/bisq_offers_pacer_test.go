package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bisqgrpc "dexunifiedapi/bisq_grpc/go"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCallPacerFirstCallRunsAtOnce(t *testing.T) {
	p := newCallPacer(time.Hour)
	started := time.Now()
	if err := p.do(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("do = %v, want nil", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("first call waited %v, want no wait", elapsed)
	}
}

func TestCallPacerSpacesAndSerialisesConcurrentCalls(t *testing.T) {
	const spacing = 40 * time.Millisecond
	p := newCallPacer(spacing)

	var mu sync.Mutex
	type window struct{ start, end time.Time }
	var calls []window
	var inFlight atomic.Int32

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = p.do(context.Background(), func() error {
				if inFlight.Add(1) != 1 {
					t.Error("two calls ran at the same time")
				}
				start := time.Now()
				time.Sleep(5 * time.Millisecond)
				inFlight.Add(-1)
				mu.Lock()
				calls = append(calls, window{start, time.Now()})
				mu.Unlock()
				return nil
			})
		}()
	}
	wg.Wait()

	if len(calls) != 4 {
		t.Fatalf("calls = %d, want 4", len(calls))
	}
	// Calls are appended in the order they ran, because they never overlap.
	for i := 1; i < len(calls); i++ {
		if gap := calls[i].start.Sub(calls[i-1].end); gap < spacing {
			t.Fatalf("gap before call %d = %v, want >= %v", i, gap, spacing)
		}
	}
}

func TestCallPacerReturnsContextErrorWhileWaiting(t *testing.T) {
	p := newCallPacer(time.Hour)
	if err := p.do(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("first do = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	ran := false
	err := p.do(ctx, func() error { ran = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("do = %v, want context.DeadlineExceeded", err)
	}
	if ran {
		t.Fatal("call ran although its context ended during the wait")
	}
	// The slot was released: a later call can still run once the spacing allows.
	p.last = time.Time{}
	if err := p.do(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("do after cancelled wait = %v, want nil", err)
	}
}

func TestIsBisqRateLimited(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"rate meter", status.Error(codes.PermissionDenied, "the maximum allowed number of getoffers calls (1/second) has been exceeded"), true},
		{"other permission denied", status.Error(codes.PermissionDenied, "not allowed"), false},
		{"wrong password", status.Error(codes.Unauthenticated, "incorrect 'password' rpc header value"), false},
		{"unavailable", status.Error(codes.Unavailable, "connection refused"), false},
		{"plain error", errors.New("has been exceeded"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := isBisqRateLimited(tc.err); got != tc.want {
			t.Errorf("%s: isBisqRateLimited = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// meteredOffersServer reproduces the daemon's GetOffers rate meter: a call that
// arrives within one second of an accepted call is rejected with the daemon's
// PERMISSION_DENIED message (GrpcCallRateMeter treats a timestamp as stale only
// once it is more than one second old).
type meteredOffersServer struct {
	bisqgrpc.UnimplementedOffersServer
	mu         sync.Mutex
	accepted   []time.Time
	rejections int
	// rejectFirst makes the meter reject the first n calls regardless of timing,
	// standing in for another client that used up the window.
	rejectFirst int
}

func (s *meteredOffersServer) GetOffers(_ context.Context, req *bisqgrpc.GetOffersRequest) (*bisqgrpc.GetOffersReply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	limited := s.rejectFirst > 0
	if limited {
		s.rejectFirst--
	} else if n := len(s.accepted); n > 0 && !s.accepted[n-1].Before(now.Add(-time.Second)) {
		limited = true
	}
	if limited {
		s.rejections++
		return nil, status.Error(codes.PermissionDenied,
			"the maximum allowed number of getoffers calls (1/second) has been exceeded")
	}
	s.accepted = append(s.accepted, now)
	return &bisqgrpc.GetOffersReply{Offers: []*bisqgrpc.OfferInfo{
		{Id: req.CurrencyCode + "-" + req.Direction, Price: "54000", Amount: 10_000_000},
	}}, nil
}

// The scheduler's two workers can reach bisq at the same moment. Both markets
// must still come back complete, without a single rate-limit rejection.
func TestFetchBisqConcurrentMarketsStayUnderDaemonRateLimit(t *testing.T) {
	impl := &meteredOffersServer{}
	startFakeBisqDaemon(t, impl)

	markets := []struct{ currency, direction string }{
		{"EUR", "ask"}, {"EUR", "bid"}, {"USD", "ask"},
	}
	results := make([]*fetchResult, len(markets))
	var wg sync.WaitGroup
	for i, m := range markets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = fetchBisqCurrency(context.Background(), m.direction, m.currency, 54000)
		}()
	}
	wg.Wait()

	for i, r := range results {
		if r == nil || len(r.Offers) != 1 {
			t.Fatalf("market %v: result = %+v, want one offer", markets[i], r)
		}
	}
	if impl.rejections != 0 {
		t.Fatalf("daemon rejected %d calls, want 0", impl.rejections)
	}
}

// Another client may use up the daemon's window between our calls. One
// rejection is retried after the spacing instead of losing the market.
func TestFetchBisqRetriesOnceWhenRateLimited(t *testing.T) {
	impl := &meteredOffersServer{rejectFirst: 1}
	startFakeBisqDaemon(t, impl)

	result := fetchBisqCurrency(context.Background(), "ask", "EUR", 54000)
	if result == nil || len(result.Offers) != 1 {
		t.Fatalf("result = %+v, want one offer after the retry", result)
	}
	if impl.rejections != 1 || len(impl.accepted) != 1 {
		t.Fatalf("rejections=%d accepted=%d, want 1 and 1", impl.rejections, len(impl.accepted))
	}
}

func TestFetchBisqGivesUpAfterSecondRateLimit(t *testing.T) {
	impl := &meteredOffersServer{rejectFirst: 5}
	startFakeBisqDaemon(t, impl)

	if result := fetchBisqCurrency(context.Background(), "ask", "EUR", 54000); result != nil {
		t.Fatalf("result = %+v, want nil when the daemon keeps rejecting", result)
	}
	if impl.rejections != bisqGetOffersAttempts {
		t.Fatalf("daemon saw %d calls, want %d", impl.rejections, bisqGetOffersAttempts)
	}
}

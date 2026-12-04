package main

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The Bisq v1 daemon allows one GetOffers call per second, counted across all
// clients (GrpcOffersService: GrpcCallRateMeter(1, SECONDS)). A call inside
// that window is closed with PERMISSION_DENIED. The fetch scheduler runs two
// workers and the daemon answers in milliseconds, so two bisq markets could
// reach it within one second; the second market was then lost and the whole
// bisq run counted as "incomplete".
//
// bisqOffersPacer runs GetOffers calls one at a time and starts each one at
// least bisqGetOffersSpacing after the previous one returned. The daemon
// records a call when it arrives, before it sends the reply, so measuring the
// gap from the reply keeps it above one second on the daemon's clock as well.
// The extra 100 ms absorbs scheduling jitter on either side.
const bisqGetOffersSpacing = 1100 * time.Millisecond

// bisqGetOffersAttempts allows one retry when the daemon still reports the
// rate limit, e.g. because another client called GetOffers in between.
const bisqGetOffersAttempts = 2

var bisqOffersPacer = newCallPacer(bisqGetOffersSpacing)

// callPacer serialises calls and enforces a minimum gap between the end of one
// call and the start of the next.
type callPacer struct {
	slot    chan struct{} // holds one token while a call (or its wait) runs
	spacing time.Duration
	last    time.Time // when the previous call returned; zero before the first
}

func newCallPacer(spacing time.Duration) *callPacer {
	return &callPacer{slot: make(chan struct{}, 1), spacing: spacing}
}

// do waits for its turn and for the spacing, then runs call. It returns
// ctx.Err() without running call when ctx ends while waiting. last is only
// touched while the slot is held, so no further locking is needed.
func (p *callPacer) do(ctx context.Context, call func() error) error {
	select {
	case p.slot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-p.slot }()

	if !p.last.IsZero() {
		if wait := p.spacing - time.Since(p.last); wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	err := call()
	p.last = time.Now()
	return err
}

// isBisqRateLimited reports whether err is the daemon's call-rate rejection.
// The daemon reports a wrong API password as UNAUTHENTICATED, so
// PERMISSION_DENIED with this text only comes from the rate meter.
func isBisqRateLimited(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.PermissionDenied &&
		strings.Contains(st.Message(), "has been exceeded")
}

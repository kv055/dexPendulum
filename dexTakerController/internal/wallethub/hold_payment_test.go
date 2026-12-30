package lnd

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// routerFake answers tracking with track and records submissions.
type routerFake struct {
	track func(hash string, stream grpc.ServerStream) error
	send  func(req *routerrpc.SendPaymentRequest, stream grpc.ServerStream) error
	calls []string
}

func (f *routerFake) client(t *testing.T) *Client {
	return fakeServer{stream: func(method string, stream grpc.ServerStream) error {
		f.calls = append(f.calls, method)
		switch method {
		case "TrackPaymentV2":
			var req routerrpc.TrackPaymentRequest
			if err := stream.RecvMsg(&req); err != nil {
				return err
			}
			if req.NoInflightUpdates {
				t.Error("tracking must report in-flight payments")
			}
			return f.track(hex.EncodeToString(req.PaymentHash), stream)
		case "SendPaymentV2":
			if f.send == nil {
				t.Error("payment submitted")
				return status.Error(codes.Unimplemented, "unexpected submission")
			}
			var req routerrpc.SendPaymentRequest
			if err := stream.RecvMsg(&req); err != nil {
				return err
			}
			return f.send(&req, stream)
		}
		return unexpected(t, method)
	}}.client(t)
}

func paymentNotFound(string, grpc.ServerStream) error {
	return status.Error(codes.NotFound, "payment isn't initiated")
}

// holdOpen reports a status and keeps the stream open like a real held
// invoice: waiting for its end would deadlock.
func holdOpen(stream grpc.ServerStream, hash string, statuses ...lnrpc.Payment_PaymentStatus) error {
	for _, s := range statuses {
		if err := stream.SendMsg(&lnrpc.Payment{PaymentHash: hash, Status: s}); err != nil {
			return err
		}
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func TestHoldPaymentTracksBeforeSendingAndReturnsInFlight(t *testing.T) {
	hash := strings.Repeat("a", 64)
	fake := routerFake{track: paymentNotFound, send: func(req *routerrpc.SendPaymentRequest, stream grpc.ServerStream) error {
		if req.PaymentRequest != "invoice" || req.FeeLimitSat != 25 || req.CltvLimit != 2016 || req.TimeoutSeconds != 60 || req.NoInflightUpdates || req.Cancelable {
			t.Errorf("wrong router request: %v", req)
		}
		// The deadline must exceed LND's own 60s payment timeout.
		if end, ok := stream.Context().Deadline(); !ok || time.Until(end) < 60*time.Second {
			t.Errorf("deadline %v is shorter than LND's payment timeout", time.Until(end))
		}
		return holdOpen(stream, hash, lnrpc.Payment_INITIATED, lnrpc.Payment_IN_FLIGHT)
	}}
	got, err := fake.client(t).HoldPayment(t.Context(), "invoice", hash, 25)
	if err != nil || got != "IN_FLIGHT" || strings.Join(fake.calls, ",") != "TrackPaymentV2,SendPaymentV2" {
		t.Fatalf("status=%s err=%v calls=%v", got, err, fake.calls)
	}
}

func TestHoldPaymentDoesNotResubmitExistingOrAmbiguousPayments(t *testing.T) {
	hash := strings.Repeat("a", 64)
	reply := func(h string, s lnrpc.Payment_PaymentStatus) func(string, grpc.ServerStream) error {
		return func(_ string, stream grpc.ServerStream) error { return holdOpen(stream, h, s) }
	}
	for name, tc := range map[string]struct {
		track func(string, grpc.ServerStream) error
		want  string // empty: must fail
	}{
		"in flight":            {reply(hash, lnrpc.Payment_IN_FLIGHT), "IN_FLIGHT"},
		"succeeded":            {reply(hash, lnrpc.Payment_SUCCEEDED), "SUCCEEDED"},
		"failed":               {reply(hash, lnrpc.Payment_FAILED), "FAILED"},
		"wrong hash":           {reply(strings.Repeat("b", 64), lnrpc.Payment_IN_FLIGHT), ""},
		"unknown status":       {reply(hash, 99), ""},
		"unavailable":          {func(string, grpc.ServerStream) error { return status.Error(codes.Unavailable, "unavailable") }, ""},
		"wallet locked":        {func(string, grpc.ServerStream) error { return errors.New("wallet locked, unlock it") }, ""},
		"ended with no answer": {func(string, grpc.ServerStream) error { return nil }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			fake := routerFake{track: tc.track}
			got, err := fake.client(t).HoldPayment(t.Context(), "invoice", hash, 10)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("status=%q err=%v, want %q", got, err, tc.want)
			}
			if len(fake.calls) != 1 {
				t.Fatalf("calls=%v", fake.calls)
			}
		})
	}
}

func TestShortHoldDeadlineOnlyAllowsTracking(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fake := routerFake{track: paymentNotFound}
	if _, err := fake.client(t).HoldPayment(ctx, "invoice", strings.Repeat("a", 64), 1); !errors.Is(err, context.DeadlineExceeded) || len(fake.calls) != 1 {
		t.Fatalf("err=%v calls=%v", err, fake.calls)
	}
}

func TestPayInvoiceUsesFeeLimitFixed(t *testing.T) {
	for _, limit := range []int64{17, 0} { // 0 means "no fee", not LND's default
		c := fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
			r, ok := req.(*lnrpc.SendRequest)
			if !ok {
				return nil, unexpected(t, method)
			}
			fixed, ok := r.FeeLimit.GetLimit().(*lnrpc.FeeLimit_Fixed)
			if r.PaymentRequest != "lnbc1invoice" || !ok || fixed.Fixed != limit {
				t.Errorf("wrong payment request: %v", r)
			}
			return &lnrpc.SendResponse{PaymentPreimage: []byte("aa")}, nil
		}}.client(t)
		if _, err := c.PayInvoice(t.Context(), "lnbc1invoice", limit); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPayInvoiceRejectsNegativeFeeLimit(t *testing.T) {
	if _, err := (fakeServer{}).client(t).PayInvoice(t.Context(), "lnbc1test", -1); err == nil {
		t.Fatal("expected error for negative feeLimitSat")
	}
}

// A payment without LND's answer may have been sent. It must neither look like
// LND's verdict nor be sent again.
func TestPaymentErrorsSeparateVerdictFromUnknownOutcome(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  func(drop func()) (*lnrpc.SendResponse, error)
		cancel  bool
		verdict string // empty: outcome unknown
		is      error
	}{
		"payment failed": {answer: func(func()) (*lnrpc.SendResponse, error) { return &lnrpc.SendResponse{PaymentError: "no_route"}, nil }, verdict: "payment failed: no_route"},
		"rejected":       {answer: func(func()) (*lnrpc.SendResponse, error) { return nil, errors.New("invoice is already paid") }, verdict: "invoice is already paid"},
		"unavailable":    {answer: func(func()) (*lnrpc.SendResponse, error) { return nil, status.Error(codes.Unavailable, "gone") }},
		"internal":       {answer: func(func()) (*lnrpc.SendResponse, error) { return nil, status.Error(codes.Internal, "stream reset") }},
		"timeout":        {answer: func(func()) (*lnrpc.SendResponse, error) { return nil, status.Error(codes.DeadlineExceeded, "late") }, is: context.DeadlineExceeded},
		"connection lost": {answer: func(drop func()) (*lnrpc.SendResponse, error) {
			go drop()
			time.Sleep(time.Second)
			return nil, errors.New("too late")
		}},
		"cancelled": {answer: func(func()) (*lnrpc.SendResponse, error) { time.Sleep(time.Second); return nil, errors.New("too late") }, cancel: true, is: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			var stop func()
			addr, certPath, stop := fakeServer{unary: func(context.Context, string, any) (any, error) {
				calls++
				if tc.cancel {
					cancel()
				}
				resp, err := tc.answer(func() { stop() })
				if err != nil {
					return nil, err
				}
				return resp, nil
			}}.start(t)
			c, err := connect(addr, certPath)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_, err = c.PayInvoice(ctx, "lnbc1", 5)
			if err == nil {
				t.Fatal("expected an error")
			}
			var api *LNDAPIError
			var transport net.Error
			if tc.verdict != "" {
				if !strings.Contains(err.Error(), tc.verdict) || errors.As(err, &transport) {
					t.Fatalf("LND's verdict %q lost: %v", tc.verdict, err)
				}
			} else if errors.As(err, &api) || !errors.As(err, &transport) || strings.Contains(err.Error(), "payment failed") {
				t.Fatalf("unknown outcome reported as a failure: %v", err)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("error %v does not match %v", err, tc.is)
			}
			stop() // wait for handlers before reading calls
			if calls != 1 {
				t.Fatalf("payment sent %d times", calls)
			}
		})
	}
}

package lnd

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"google.golang.org/grpc/codes"
)

// routerCallTimeout exceeds LND's 60s payment timeout so LND finishes cleanly
// instead of an early client cancel leaving an ambiguous payment attempt.
const routerCallTimeout = 75 * time.Second

// TrackHoldPayment returns the first current router status without waiting for
// settlement. NOT_FOUND is distinct from an unreachable or unavailable node.
func (c *Client) TrackHoldPayment(ctx context.Context, hash string) (string, error) {
	raw, err := hex.DecodeString(hash)
	if err != nil || len(raw) != 32 {
		return "", fmt.Errorf("invalid payment hash")
	}
	status, err := c.routerPayment(ctx, "routerrpc.Router/TrackPaymentV2", hash, func(ctx context.Context) (paymentStream, error) {
		return c.router.TrackPaymentV2(ctx, &routerrpc.TrackPaymentRequest{PaymentHash: raw})
	})
	var api *LNDAPIError
	if errors.As(err, &api) && api.Code == codes.NotFound {
		return "NOT_FOUND", nil
	}
	return status, err
}

// HoldPayment reconciles by hash before submitting. Closing the observing
// stream does not cancel LND's payment; future calls track the same HTLC. FAILED is not
// automatically retried, and an unknown RPC result is never treated as absent.
func (c *Client) HoldPayment(ctx context.Context, invoice, hash string, feeSat int64) (string, error) {
	status, err := c.TrackHoldPayment(ctx, hash)
	if err != nil || status != "NOT_FOUND" {
		return status, err
	}
	if feeSat < 0 {
		return "", fmt.Errorf("negative routing fee limit")
	}
	// Do not start a new payment late in a worker pass. A fresh pass can
	// still track any existing payment by hash under a shorter deadline.
	if end, ok := ctx.Deadline(); ok && time.Until(end) < routerCallTimeout {
		return "", fmt.Errorf("insufficient time to observe a new hold payment: %w", context.DeadlineExceeded)
	}
	return c.routerPayment(ctx, "routerrpc.Router/SendPaymentV2", hash, func(ctx context.Context) (paymentStream, error) {
		return c.router.SendPaymentV2(ctx, &routerrpc.SendPaymentRequest{
			PaymentRequest: invoice,
			FeeLimitSat:    feeSat,
			TimeoutSeconds: 60,
			// Mainnet RoboSats and Mostro hold invoices require 288-720+ CLTV
			// blocks plus multi-hop routing deltas; 2016 blocks (14 days, LND's
			// standard mainnet ceiling) accommodates them while still bounding
			// locktime.
			CltvLimit: 2016,
		})
	})
}

type paymentStream interface {
	Recv() (*lnrpc.Payment, error)
}

// routerPayment opens a payment stream and returns its first meaningful status.
func (c *Client) routerPayment(ctx context.Context, method, hash string, open func(context.Context) (paymentStream, error)) (string, error) {
	if c == nil || c.conn == nil {
		return "", fmt.Errorf("LND client is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, routerCallTimeout)
	defer cancel()
	stream, err := open(ctx)
	if err != nil {
		return "", callError(method, err)
	}
	for {
		payment, err := stream.Recv()
		if err != nil {
			return "", streamError(method, err)
		}
		if !strings.EqualFold(payment.PaymentHash, hash) {
			return "", fmt.Errorf("LND payment hash mismatch")
		}
		switch payment.Status {
		case lnrpc.Payment_IN_FLIGHT, lnrpc.Payment_SUCCEEDED, lnrpc.Payment_FAILED:
			return payment.Status.String(), nil
		case lnrpc.Payment_INITIATED, lnrpc.Payment_UNKNOWN: //nolint:staticcheck // older LNDs still send UNKNOWN
			continue
		default:
			return "", fmt.Errorf("unexpected LND payment status")
		}
	}
}

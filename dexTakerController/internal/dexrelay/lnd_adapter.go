package dexrelay

import (
	"context"
	"fmt"
	"time"

	lnd "dexTakerController/internal/wallethub"
)

// LNDAdapter wraps wallethub.Client for dexaccount.LNDRelay.
type LNDAdapter struct {
	Client *lnd.Client
}

// SendOnChain relays BTC on-chain via LND.
func (a LNDAdapter) SendOnChain(ctx context.Context, toAddress string, amountSat, satPerVbyte int64) (string, error) {
	if a.Client == nil {
		return "", fmt.Errorf("LND client is not configured")
	}
	return a.Client.SendOnChain(ctx, toAddress, amountSat, satPerVbyte)
}

// PayInvoice pays a BOLT11 invoice without returning the secret preimage. Callers
// persist the decoded payment hash as the non-secret receipt identifier.
func (a LNDAdapter) PayInvoice(ctx context.Context, paymentRequest string, feeLimitSat int64) (string, error) {
	if a.Client == nil {
		return "", fmt.Errorf("LND client is not configured")
	}
	_, err := a.Client.PayInvoice(ctx, paymentRequest, feeLimitSat)
	if err != nil {
		return "", err
	}
	return "", nil
}

func (a LNDAdapter) DecodeInvoice(ctx context.Context, paymentRequest string) (*lnd.DecodedInvoice, error) {
	if a.Client == nil {
		return nil, fmt.Errorf("LND client is not configured")
	}
	return a.Client.DecodeInvoice(ctx, paymentRequest)
}

// ConfirmedBalanceForAddress returns the confirmed satoshi balance at a hub address.
func (a LNDAdapter) ConfirmedBalanceForAddress(ctx context.Context, address string) (int64, error) {
	if a.Client == nil {
		return 0, fmt.Errorf("LND client is not configured")
	}
	return a.Client.ConfirmedBalanceForAddress(ctx, address)
}

// EstimateFeeRate queries LND's on-chain fee estimator for confTarget blocks.
func (a LNDAdapter) EstimateFeeRate(ctx context.Context, confTarget int) (int64, error) {
	if a.Client == nil {
		return 0, fmt.Errorf("LND client is not configured")
	}
	return a.Client.EstimateFeeRate(ctx, confTarget)
}

// SendOnChainWithLabel includes the persisted relay reference in wallet history.
func (a LNDAdapter) SendOnChainWithLabel(ctx context.Context, address string, amountSat, satPerVbyte int64, label string) (string, error) {
	if a.Client == nil {
		return "", fmt.Errorf("LND client is not configured")
	}
	return a.Client.SendOnChainWithLabel(ctx, address, amountSat, satPerVbyte, label)
}

// FindLabeledSend reconciles a recorded relay intent against LND wallet
// history. Read-only: it never sends.
func (a LNDAdapter) FindLabeledSend(ctx context.Context, address string, amountSat int64, label string) (string, bool, error) {
	if a.Client == nil {
		return "", false, fmt.Errorf("LND client is not configured")
	}
	return a.Client.FindLabeledSend(ctx, address, amountSat, label)
}

// LookupLightningPayment reconciles a recorded relay intent against LND
// payment history. Read-only: it never pays.
func (a LNDAdapter) LookupLightningPayment(ctx context.Context, paymentHash string) (string, bool, error) {
	if a.Client == nil {
		return "", false, fmt.Errorf("LND client is not configured")
	}
	return a.Client.LookupLightningPayment(ctx, paymentHash)
}

// PrepareFunding and PublishPreparedFundingWithLabel keep the absolute miner
// fee check and the durable action label on the same wallet as reconciliation.
func (a LNDAdapter) PrepareFunding(ctx context.Context, address string, amount, maxFee, rate uint64, deadline time.Time) (*lnd.PreparedFunding, error) {
	if a.Client == nil {
		return nil, fmt.Errorf("LND client is not configured")
	}
	return a.Client.PrepareFunding(ctx, address, amount, maxFee, rate, deadline)
}

func (a LNDAdapter) PublishPreparedFundingWithLabel(ctx context.Context, funding lnd.PreparedFunding, label string, deadline time.Time) error {
	if a.Client == nil {
		return fmt.Errorf("LND client is not configured")
	}
	return a.Client.PublishPreparedFundingWithLabel(ctx, funding, label, deadline)
}

func (a LNDAdapter) ReleasePreparedFunding(ctx context.Context, p lnd.PreparedFunding) {
	if a.Client != nil {
		a.Client.ReleasePreparedFunding(ctx, p)
	}
}

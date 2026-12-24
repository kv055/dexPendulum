package cexaccount

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"dexTakerController/internal/bitcoin"
)

type FundingSource interface {
	ProveFunding(context.Context, string, string, uint64, int64) (*bitcoin.FundingProof, error)
}

func withdrawalSats(amount float64) (uint64, error) {
	sats := amount * 1e8
	if !(sats >= 0 && sats <= 21e6*1e8 && math.Abs(sats-math.Round(sats)) < 1e-5) {
		return 0, fmt.Errorf("invalid withdrawal amount")
	}
	return uint64(math.Round(sats)), nil
}

// ErrWithdrawalFailed reports a terminal failed/cancelled/rejected CEX
// withdrawal so downstream workers park and alert instead of retrying forever.
var ErrWithdrawalFailed = errors.New("cex withdrawal failed")

// VerifyWithdrawal binds the exchange receipt to an independently decoded
// output. A pending transfer returns no proof. A wallet balance is never proof.
func VerifyWithdrawal(ctx context.Context, source FundingSource, status *WithdrawalStatus, provider, id, hash, address string, amount float64) (*bitcoin.FundingProof, error) {
	if source == nil || status == nil || provider == "" || !strings.EqualFold(status.Provider, provider) || id == "" || status.WithdrawalID != id || address == "" ||
		(status.Address != "" && status.Address != address) || (hash != "" && hash != status.TxHash) {
		return nil, fmt.Errorf("withdrawal identity or destination mismatch")
	}
	switch strings.ToLower(status.CexStatus) {
	case "completed", "settled":
	case "failed", "cancelled", "rejected":
		return nil, fmt.Errorf("%w: withdrawal %s is %s", ErrWithdrawalFailed, id, status.CexStatus)
	default:
		return nil, nil
	}
	if status.TxHash == "" {
		return nil, nil
	}
	gross, err := withdrawalSats(amount)
	if err != nil || gross == 0 {
		return nil, fmt.Errorf("invalid expected withdrawal")
	}
	fee, err := withdrawalSats(status.FeeBTC)
	if err != nil || fee >= gross {
		return nil, fmt.Errorf("invalid withdrawal fee")
	}
	// Coinbase sends the requested net value and charges its fee separately.
	net := gross
	if !strings.EqualFold(provider, "coinbase") {
		net -= fee
	}
	if status.AmountBTC != "" {
		reported, err := strconv.ParseFloat(status.AmountBTC, 64)
		sats, convErr := withdrawalSats(reported)
		if err != nil || convErr != nil || (sats != gross && sats != net) {
			return nil, fmt.Errorf("withdrawal receipt amount mismatch")
		}
	}
	proof, err := source.ProveFunding(ctx, status.TxHash, address, net, 1)
	if errors.Is(err, bitcoin.ErrFundingUnconfirmed) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if proof == nil || proof.TxID != status.TxHash || proof.Address != address || proof.Confirmations < 1 || (proof.AmountSats != net && proof.AmountSats != gross) {
		return nil, fmt.Errorf("withdrawal output does not match receipt")
	}
	return proof, nil
}

package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	"dexTakerController/internal/swap"
	lnd "dexTakerController/internal/wallethub"
)

// lndBoltzRuntime exposes only the wallet operations required by the embedded
// Boltz coordinator. Rescue material remains inside the encrypted swap store.
type lndBoltzRuntime struct{ client *lnd.Client }

func (a lndBoltzRuntime) CreateSwapInvoice(ctx context.Context, amountSat int64) (swap.Invoice, error) {
	if a.client == nil || amountSat <= 0 {
		return swap.Invoice{}, fmt.Errorf("invalid LND swap invoice request")
	}
	// Route hints are required: the LSP channel is private by default, and
	// without hints Boltz cannot find a path to pay this invoice. Use a 24h
	// expiry (86400s) so slow mainnet block confirmations do not expire the
	// invoice before Boltz can settle the submarine swap.
	response, err := a.client.CreateRoutableInvoice(ctx, amountSat*1000, "Boltz submarine swap", 86400)
	if err != nil {
		return swap.Invoice{}, err
	}
	if response == nil || strings.TrimSpace(response.PaymentRequest) == "" || len(response.RHash) == 0 {
		return swap.Invoice{}, fmt.Errorf("LND returned an incomplete swap invoice")
	}
	return swap.Invoice{PaymentRequest: response.PaymentRequest, PaymentHash: hex.EncodeToString(response.RHash)}, nil
}

// SwapFeeRate is the live on-chain fee rate for swap lockups and refunds,
// targeting confirmation within two blocks.
func (a lndBoltzRuntime) SwapFeeRate(ctx context.Context) (int64, error) {
	if a.client == nil {
		return 0, fmt.Errorf("LND wallet is not configured")
	}
	return a.client.EstimateFeeRate(ctx, 2)
}

func (a lndBoltzRuntime) NewRefundAddress(ctx context.Context) (string, error) {
	if a.client == nil {
		return "", fmt.Errorf("LND refund wallet is not configured")
	}
	return a.client.NewAddress(ctx)
}

func (a lndBoltzRuntime) ConfirmedOnChainBTC(ctx context.Context) (float64, error) {
	if a.client == nil {
		return 0, fmt.Errorf("LND wallet is not configured")
	}
	balance, err := a.client.OnChainBalance(ctx)
	if err != nil {
		return 0, err
	}
	return float64(lnd.SpendableConfirmedSat(balance)) / 1e8, nil
}

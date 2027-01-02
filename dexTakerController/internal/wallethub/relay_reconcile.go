package lnd

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/lightningnetwork/lnd/lnrpc"
)

// ── relay reconciliation ──────────────────────────────────────────────────────
//
// The dexrelay worker persists a payment intent BEFORE broadcasting and, on
// resume, reconciles that intent against LND wallet history instead of
// re-sending. These queries are read-only: they never move funds.

// FindOnChainSend requires a unique outgoing transaction with an exact external
// output. The wallet debit includes fees and other outputs and proves no amount
// for a particular recipient.
func (c *Client) FindOnChainSend(ctx context.Context, address string, amountSat int64) (string, bool, error) {
	return c.findOnChainSend(ctx, address, amountSat, "")
}

// FindLabeledSend also binds a relay to its durable intent across restarts.
func (c *Client) FindLabeledSend(ctx context.Context, address string, amountSat int64, label string) (string, bool, error) {
	if strings.TrimSpace(label) == "" {
		return "", false, fmt.Errorf("relay label is required")
	}
	return c.findOnChainSend(ctx, address, amountSat, label)
}

func (c *Client) findOnChainSend(ctx context.Context, address string, amountSat int64, label string) (string, bool, error) {
	address = strings.TrimSpace(address)
	if address == "" || amountSat <= 0 {
		return "", false, fmt.Errorf("address and a positive amount are required")
	}
	resp, err := c.node.GetTransactions(ctx, &lnrpc.GetTransactionsRequest{})
	if err != nil {
		return "", false, err
	}
	var match string
	for _, tx := range resp.Transactions {
		if label != "" && tx.Label != label {
			continue
		}
		// Only transactions that took money out of the wallet can be a send.
		if tx.Amount >= 0 || tx.NumConfirmations < 0 || strings.TrimSpace(tx.TxHash) == "" {
			continue
		}
		for _, out := range tx.OutputDetails {
			if out.IsOurAddress || out.Address != address || out.Amount != amountSat {
				continue
			}
			if match != "" {
				return "", false, fmt.Errorf("multiple outputs match relay intent")
			}
			match = tx.TxHash
		}
	}
	return match, match != "", nil
}

// FindRefund looks for a confirmed transaction that brought an earlier payment back:
// it spends an output of depositTxID that was not ours. The amount is what our wallet
// received, after the mining fee.
func (c *Client) FindRefund(ctx context.Context, depositTxID string) (txid string, amountSat int64, err error) {
	depositTxID = strings.ToLower(strings.TrimSpace(depositTxID))
	if depositTxID == "" {
		return "", 0, fmt.Errorf("deposit transaction is required")
	}
	resp, err := c.node.GetTransactions(ctx, &lnrpc.GetTransactionsRequest{})
	if err != nil {
		return "", 0, err
	}
	for _, tx := range resp.Transactions {
		if tx.NumConfirmations < 1 || !slices.ContainsFunc(tx.PreviousOutpoints, func(in *lnrpc.PreviousOutPoint) bool {
			return !in.IsOurOutput && strings.HasPrefix(strings.ToLower(in.Outpoint), depositTxID+":")
		}) {
			continue
		}
		var received int64
		for _, out := range tx.OutputDetails {
			if out.IsOurAddress {
				received += out.Amount
			}
		}
		if received > 0 { // The deposit has one output for the trade, so only one refund exists.
			return tx.TxHash, received, nil
		}
	}
	return "", 0, nil
}

// LookupLightningPayment returns the LND status (SUCCEEDED, FAILED, IN_FLIGHT,
// …) of the outgoing payment for paymentHash, or found=false when router
// history has no such payment. Tracks the single payment so active nodes with
// large payment histories cannot hit response size caps. Read-only: it never
// pays.
func (c *Client) LookupLightningPayment(ctx context.Context, paymentHash string) (string, bool, error) {
	want, ok := paymentHashBytes(paymentHash)
	if !ok {
		return "", false, fmt.Errorf("invalid payment hash")
	}
	status, err := c.TrackHoldPayment(ctx, hex.EncodeToString(want))
	if err != nil {
		return "", false, err
	}
	if status == "NOT_FOUND" {
		return "", false, nil
	}
	return status, true, nil
}

// paymentHashBytes decodes a 32-byte payment hash from hex or base64.
func paymentHashBytes(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
		return b, true
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == 32 {
		return b, true
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil && len(b) == 32 {
		return b, true
	}
	return nil, false
}

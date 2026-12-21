package lnd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// ── relay reconciliation ──────────────────────────────────────────────────────
//
// The dexrelay worker persists a payment intent BEFORE broadcasting and, on
// resume, reconciles that intent against LND wallet history instead of
// re-sending. These queries are read-only: they never move funds.

// OnChainOutputDetail is one output of a wallet transaction.
type OnChainOutputDetail struct {
	// Address is the output destination address.
	Address string `json:"address"`
	// Amount is the output value in satoshis (LND REST encodes int64 as a string).
	Amount       string `json:"amount"`
	IsOurAddress bool   `json:"is_our_address"`
}

// OnChainTransaction is one entry of LND's wallet transaction history.
type OnChainTransaction struct {
	// TxHash is the transaction id.
	TxHash string `json:"tx_hash"`
	// Amount is the net wallet value change in satoshis (LND REST encodes
	// int64 as a string; negative when funds left the wallet).
	Amount string `json:"amount"`
	// NumConfirmations is the confirmation depth.
	NumConfirmations int64 `json:"num_confirmations"`
	// TotalFees is the fee paid in satoshis (LND REST encodes int64 as a string).
	TotalFees string `json:"total_fees"`
	// DestAddresses lists the non-change destination addresses.
	DestAddresses []string `json:"dest_addresses"`
	// OutputDetails carries the per-output address and value when LND reports it.
	OutputDetails []OnChainOutputDetail `json:"output_details"`
	// Label is the optional transaction label.
	Label string `json:"label"`
}

// ListOnChainTransactions returns the LND wallet's on-chain transaction history.
func (c *Client) ListOnChainTransactions(ctx context.Context) ([]OnChainTransaction, error) {
	var resp struct {
		Transactions []OnChainTransaction `json:"transactions"`
	}
	if err := c.get(ctx, "/v1/transactions", &resp); err != nil {
		return nil, err
	}
	return resp.Transactions, nil
}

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
	txs, err := c.ListOnChainTransactions(ctx)
	if err != nil {
		return "", false, err
	}
	var match string
	for _, tx := range txs {
		if label != "" && tx.Label != label {
			continue
		}
		net, err := strconv.ParseInt(tx.Amount, 10, 64)
		if err != nil || net >= 0 || tx.NumConfirmations < 0 || strings.TrimSpace(tx.TxHash) == "" {
			continue
		}
		for _, out := range tx.OutputDetails {
			if out.IsOurAddress || out.Address != address {
				continue
			}
			amt, err := strconv.ParseInt(out.Amount, 10, 64)
			if err != nil || amt != amountSat {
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

// LookupLightningPayment returns the LND status (SUCCEEDED, FAILED, IN_FLIGHT,
// …) of the outgoing payment for paymentHash, or found=false when history has
// no such payment. The hash may be hex (as returned by DecodeInvoice) or
// base64 (as returned inside ListPayments); both are normalized before the
// comparison. Read-only: it never pays.
func (c *Client) LookupLightningPayment(ctx context.Context, paymentHash string) (string, bool, error) {
	want, ok := paymentHashBytes(paymentHash)
	if !ok {
		return "", false, fmt.Errorf("invalid payment hash")
	}
	payments, err := c.ListPayments(ctx, true)
	if err != nil {
		return "", false, err
	}
	for _, p := range payments {
		got, ok := paymentHashBytes(p.PaymentHash)
		if !ok {
			if strings.EqualFold(strings.TrimSpace(p.PaymentHash), strings.TrimSpace(paymentHash)) {
				return p.Status, true, nil
			}
			continue
		}
		if bytes.Equal(got, want) {
			return p.Status, true, nil
		}
	}
	return "", false, nil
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

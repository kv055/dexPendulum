// Package swap contains the fail-closed policy and durable-state contract for
// RoboSats submarine swaps. It has no generic rebalancing entry point.
package swap

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"time"
)

const StrategySubmarineSwap = "submarine_swap"

// ErrSettlementPending indicates a submarine swap lockup has been broadcast and
// durably persisted as funded, and settlement is still awaiting on-chain
// confirmation / Boltz claim. Callers should wait and retry on a future pass
// rather than parking the trade for manual review.
var ErrSettlementPending = errors.New("boltz submarine swap settlement still pending")

// ExecutionError identifies failures at or after an irreversible swap
// boundary. Callers use FundsMayHaveMoved to choose between a terminal safe
// failure and a manual-reconciliation state.
type ExecutionError struct {
	Stage             string
	FundsMayHaveMoved bool
	Pending           bool
	Err               error
}

func (e *ExecutionError) Error() string { return e.Err.Error() }
func (e *ExecutionError) Unwrap() error { return e.Err }
func (e *ExecutionError) IsPending() bool {
	return e.Pending || errors.Is(e.Err, ErrSettlementPending)
}

type Quote struct {
	LightningOutputSat int64 `json:"lightning_output_sat"`
	LockupAmountSat    int64 `json:"lockup_amount_sat"`
	ServiceFeeSat      int64 `json:"service_fee_sat"`
	MinerFeeSat        int64 `json:"miner_fee_sat"`
	FundingTxFeeSat    int64 `json:"funding_tx_fee_sat"`
	// FundingSatPerVByte is the rate the lockup transaction is broadcast at;
	// FundingTxFeeSat caps the fee of the actual wallet transaction.
	FundingSatPerVByte int64     `json:"funding_sat_per_vbyte,omitempty"`
	ExpiresAt          time.Time `json:"expires_at"`
}

// Validate rejects an unsafe quote before the first irreversible action.
func (q Quote) Validate(now time.Time, maxAbsoluteSat, maxRelativePPM int64) error {
	if q.LightningOutputSat <= 0 || q.LockupAmountSat < q.LightningOutputSat {
		return fmt.Errorf("invalid submarine-swap quote amount")
	}
	if q.ExpiresAt.IsZero() || !q.ExpiresAt.After(now) {
		return fmt.Errorf("submarine-swap quote has expired")
	}
	if maxAbsoluteSat <= 0 || maxRelativePPM <= 0 {
		return fmt.Errorf("submarine swaps require both absolute and relative fee ceilings")
	}
	if q.ServiceFeeSat < 0 || q.MinerFeeSat < 0 || q.FundingTxFeeSat < 0 {
		return fmt.Errorf("invalid negative submarine-swap fee")
	}
	if q.LockupAmountSat > math.MaxInt64-q.FundingTxFeeSat || q.ServiceFeeSat > math.MaxInt64-q.MinerFeeSat || q.ServiceFeeSat+q.MinerFeeSat > math.MaxInt64-q.FundingTxFeeSat {
		return fmt.Errorf("submarine-swap amount or fee overflow")
	}
	fee := q.ServiceFeeSat + q.MinerFeeSat + q.FundingTxFeeSat
	if fee > maxAbsoluteSat {
		return fmt.Errorf("submarine-swap fee %d sats exceeds absolute ceiling %d sats", fee, maxAbsoluteSat)
	}
	feeHi, feeLo := bits.Mul64(uint64(fee), 1_000_000)
	capHi, capLo := bits.Mul64(uint64(q.LightningOutputSat), uint64(maxRelativePPM))
	if feeHi > capHi || (feeHi == capHi && feeLo > capLo) {
		return fmt.Errorf("submarine-swap fee exceeds relative ceiling %d ppm", maxRelativePPM)
	}
	return nil
}

// Record is safe to expose to APIs. Rescue material never belongs here.
type Record struct {
	ID                 string    `json:"id"`
	ReservationID      string    `json:"-"`
	TradeID            uint      `json:"trade_id,omitempty"`
	Strategy           string    `json:"strategy"`
	State              string    `json:"state"`
	LightningOutputSat int64     `json:"lightning_output_sat"`
	LockupAmountSat    int64     `json:"lockup_amount_sat"`
	LockupTxID         string    `json:"lockup_txid,omitempty"`
	InvoiceHash        string    `json:"invoice_hash,omitempty"`
	ServiceFeeSat      int64     `json:"service_fee_sat"`
	MinerFeeSat        int64     `json:"miner_fee_sat"`
	QuoteExpiresAt     time.Time `json:"quote_expires_at,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

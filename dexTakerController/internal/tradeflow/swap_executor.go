package tradeflow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"dexTakerController/internal/lsp"
	"dexTakerController/internal/pretrade"
	"dexTakerController/internal/swap"
)

// LiquidityPreparationError tells the trade lifecycle whether a failed
// preparation is safely terminal or requires reconciliation of possible funds.
type LiquidityPreparationError struct {
	Stage             string
	FundsMayHaveMoved bool
	Pending           bool
	Err               error
}

func (e *LiquidityPreparationError) Error() string { return e.Err.Error() }
func (e *LiquidityPreparationError) Unwrap() error { return e.Err }
func (e *LiquidityPreparationError) MayHaveMovedFunds() bool {
	return e.FundsMayHaveMoved
}
func (e *LiquidityPreparationError) IsSettlementPending() bool {
	return e.Pending
}

func preparationError(stage string, fundsMayHaveMoved bool, err error) error {
	return &LiquidityPreparationError{Stage: stage, FundsMayHaveMoved: fundsMayHaveMoved, Err: err}
}

func pendingPreparationError(stage string, fundsMayHaveMoved bool, err error) error {
	return &LiquidityPreparationError{Stage: stage, FundsMayHaveMoved: fundsMayHaveMoved, Pending: true, Err: err}
}

func liquidityPreparationFundsMayHaveMoved(err error) bool {
	var prepErr *LiquidityPreparationError
	return errors.As(err, &prepErr) && prepErr.FundsMayHaveMoved
}

type confirmedBalanceSource interface {
	ConfirmedOnChainBTC(context.Context) (float64, error)
}

// SwapExecutor is the only automatic swap entry point. It accepts a shortfall
// from a trade's read-only preparation report; it cannot perform generic rebalancing.
type SwapExecutor struct {
	Coordinator *swap.Coordinator
	Balance     confirmedBalanceSource
	Status      interface {
		Status(context.Context) (lsp.Status, error)
	}
	// LiquiditySource returns the operator's active Lightning liquidity policy
	// ("own_channels" or "lsp_channel"). When nil, PrepareOutbound uses the
	// LSP-channel path so existing callers without settings wiring keep working.
	LiquiditySource func(context.Context) (string, error)
	// OwnChannelsOutboundSat returns the node's conservative spendable outbound
	// satoshis across active self-funded channels (excluding reserves, commit
	// fees, and pending HTLCs).
	OwnChannelsOutboundSat func(context.Context) (int64, error)
}

func (e SwapExecutor) EnsureOutbound(ctx context.Context, reservationID string, tradeID uint, report *pretrade.Report) error {
	if report == nil || !report.SwapRequired {
		return nil
	}
	if e.Coordinator == nil || e.Balance == nil {
		return preparationError("configuration", false, fmt.Errorf("submarine swap executor is not configured"))
	}
	btc, err := e.Balance.ConfirmedOnChainBTC(ctx)
	if err != nil {
		return preparationError("balance_check", false, fmt.Errorf("read confirmed LND on-chain balance: %w", err))
	}
	onchain := int64(math.Floor(btc * 1e8))
	record, err := e.Coordinator.Execute(ctx, reservationID, tradeID, report.SwapShortfallSat, report.RequiredLightningSat, report.UsableOutboundSat, report.UsableInboundSat, onchain)
	if err != nil {
		var executionErr *swap.ExecutionError
		if errors.As(err, &executionErr) {
			if executionErr.IsPending() {
				return pendingPreparationError(executionErr.Stage, executionErr.FundsMayHaveMoved, err)
			}
			return preparationError(executionErr.Stage, executionErr.FundsMayHaveMoved, err)
		}
		return preparationError("swap_prepare", false, err)
	}
	if record.State != swap.StateSettled {
		return preparationError("settlement", true, fmt.Errorf("submarine swap ended in %s", record.State))
	}
	if e.Status == nil {
		return preparationError("post_swap_verification", true, fmt.Errorf("post-swap LSP liquidity verification is not configured"))
	}
	verified, err := e.Status.Status(ctx)
	if err != nil {
		return preparationError("post_swap_verification", true, fmt.Errorf("verify post-swap liquidity: %w", err))
	}
	if !verified.LSPHealthy || verified.UsableOutboundSat < report.RequiredLightningSat {
		return preparationError("post_swap_verification", true, fmt.Errorf("usable outbound liquidity after swap is %d sats; required %d sats", verified.UsableOutboundSat, report.RequiredLightningSat))
	}
	return nil
}

// PrepareOutbound is used by the hedgefull relay only after the CEX withdrawal
// is confirmed. In own_channels mode it verifies conservative spendable outbound
// balance directly across active channels and reserves it without requiring an
// LSP channel or Boltz. In lsp_channel mode it reserves the budget, swaps only
// the current shortfall, and verifies the resulting usable outbound balance.
func (e SwapExecutor) PrepareOutbound(ctx context.Context, reservationID string, tradeID uint, paymentSat, feeAllowanceSat int64) error {
	required := paymentSat + feeAllowanceSat
	if paymentSat <= 0 || feeAllowanceSat <= 0 || required <= paymentSat {
		return fmt.Errorf("invalid Lightning payment or routing-fee allowance")
	}
	if e.LiquiditySource != nil {
		source, err := e.LiquiditySource(ctx)
		if err != nil {
			return fmt.Errorf("read lightning liquidity source: %w", err)
		}
		switch strings.ToLower(strings.TrimSpace(source)) {
		case pretrade.LightningLiquidityOwnChannels, "":
			if e.OwnChannelsOutboundSat == nil {
				return fmt.Errorf("self-funded Lightning outbound balance source is not configured")
			}
			availableSat, err := e.OwnChannelsOutboundSat(ctx)
			if err != nil {
				return fmt.Errorf("read self-funded Lightning outbound balance: %w", err)
			}
			if availableSat < required {
				return fmt.Errorf("insufficient self-funded Lightning outbound liquidity: available %d sats, required %d sats", availableSat, required)
			}
			if e.Coordinator == nil {
				return fmt.Errorf("liquidity reservation coordinator is not configured")
			}
			return e.Coordinator.ReserveOutbound(ctx, reservationID, tradeID, required, availableSat, time.Now().Add(45*time.Minute))
		case pretrade.LightningLiquidityLSPChannel:
			// Fall through to the registered LSP channel + Boltz path below.
		default:
			return fmt.Errorf("unsupported lightning liquidity source %q", source)
		}
	}
	if e.Status == nil {
		return fmt.Errorf("LSP liquidity status is not configured")
	}
	status, err := e.Status.Status(ctx)
	if err != nil {
		return err
	}
	if !status.LSPHealthy {
		return fmt.Errorf("registered LSP channel unavailable: %s", status.Reason)
	}
	if status.UsableOutboundSat >= required {
		if e.Coordinator == nil {
			return fmt.Errorf("liquidity reservation coordinator is not configured")
		}
		return e.Coordinator.ReserveOutbound(ctx, reservationID, tradeID, required, status.UsableOutboundSat, time.Now().Add(45*time.Minute))
	}
	report := &pretrade.Report{
		SwapRequired:         true,
		RequiredLightningSat: required,
		SwapShortfallSat:     required - status.UsableOutboundSat,
		UsableOutboundSat:    status.UsableOutboundSat,
		UsableInboundSat:     status.UsableInboundSat,
	}
	if status.LSPInboundSat < report.SwapShortfallSat {
		return fmt.Errorf("insufficient registered LSP inbound liquidity: available %d sats, required %d sats", status.LSPInboundSat, report.SwapShortfallSat)
	}
	if err = e.EnsureOutbound(ctx, reservationID, tradeID, report); err != nil {
		return err
	}
	return nil
}
func (e SwapExecutor) Release(ctx context.Context, id string) error {
	if e.Coordinator == nil {
		return nil
	}
	return e.Coordinator.Release(ctx, id)
}

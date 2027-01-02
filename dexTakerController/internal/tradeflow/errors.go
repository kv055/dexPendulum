package tradeflow

import (
	"commons/apierror"
	"context"
	"dexTakerController/internal/cexaccount"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Codes for operator-facing trade-start failures. The dashboard branches on these.
const (
	CodeInvalidRoute      = "invalid_route"
	CodeUnsupportedRoute  = "unsupported_route"
	CodeNoHedgeVenue      = "no_hedge_venue"
	CodePreTradeFailed    = "pre_trade_checks_failed"
	CodeSpotBuyFailed     = "spot_buy_failed"
	CodeHedgeFailed       = "hedge_failed"
	CodeWithdrawalFailed  = "withdrawal_failed"
	CodeBookkeepingFailed = "bookkeeping_failed"
	CodeNeedsReconcile    = "needs_reconciliation"
	CodeTradeflowOff      = "tradeflow_unavailable"
	// CodeIdempotencyConflict marks a retried execution whose key (or
	// transaction) is already owned by another trade: in-flight, parked for
	// review, or bound to a different quote. The dashboard must not retry
	// with a fresh key; it polls the returned transaction instead.
	CodeIdempotencyConflict = "idempotency_conflict"
	// CodeIdempotencyRequired marks a new execution request without a key.
	CodeIdempotencyRequired = "idempotency_key_required"
)

// IdempotencyConflict is returned when an execution request must not start
// financial steps because its idempotency key or transaction is already owned:
// the first attempt is still in flight, is parked for review, or finished a
// different trade. TransactionID is the owning trade (0 when the winner has
// not bound its Started row yet).
type IdempotencyConflict struct {
	TransactionID uint
	Reason        string
}

func (e *IdempotencyConflict) Error() string {
	if e == nil {
		return "tradeflow: idempotent execution conflict"
	}
	if e.TransactionID > 0 {
		return fmt.Sprintf("tradeflow: execution is already owned by transaction %d: %s", e.TransactionID, e.Reason)
	}
	return fmt.Sprintf("tradeflow: execution already in progress: %s", e.Reason)
}

// ConflictTransactionID extracts the owning transaction from an
// IdempotencyConflict error.
func ConflictTransactionID(err error) (uint, bool) {
	var conflict *IdempotencyConflict
	if errors.As(err, &conflict) && conflict != nil {
		return conflict.TransactionID, true
	}
	return 0, false
}

// Trade legs, used by the dashboard to show which part of a trade failed.
const (
	LegSpot       = "spot"
	LegHedge      = "hedge"
	LegWithdrawal = "withdrawal"
	LegDEX        = "dex"
)

// RouteProblem reports a trade request the dashboard should never send. The
// operator can only retry with a fresh route, so the message says that and the
// field-level reason is kept as technical detail.
func RouteProblem(format string, args ...any) error {
	return apierror.Wrap(fmt.Errorf(format, args...), CodeInvalidRoute,
		"This trade's route is incomplete or inconsistent, so nothing was started. Close the confirmation and reopen the offer to get a fresh route; if it keeps happening, report it with the technical details.").
		WithStatus(http.StatusBadRequest)
}

// ErrMostroRoute explains Mostro's bid-over-Lightning restriction.
func ErrMostroRoute() error {
	return apierror.New(CodeUnsupportedRoute, "Mostro offers can only be taken as a bid paid over Lightning. Enable the Swap route in the liquidity target, or pick another offer.").
		WithStatus(http.StatusBadRequest)
}

// ErrHedgelessAskSide explains that hedgeless mode only takes bids.
func ErrHedgelessAskSide() error {
	return apierror.New(CodeUnsupportedRoute, "Hedgeless mode can only take offers where the maker buys bitcoin (bids). Pick a bid offer, or switch the liquidity target to hedgefull mode.").
		WithStatus(http.StatusBadRequest)
}

// CheckHedgelessVenues has the only list of DEXes and exchanges that can trade without a
// hedge. TestRefillRules checks every combination.
func CheckHedgelessVenues(dex, provider string) error {
	switch strings.ToLower(strings.TrimSpace(dex)) {
	case "bisq", "hodlhodl", "robosats", "peachbitcoin":
	default:
		return errHedgelessDEX(dex)
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "binance", "kraken", "coinbase":
		return nil
	}
	return errHedgelessProvider(provider)
}

// errHedgelessDEX explains that hedgeless mode does not support a venue.
func errHedgelessDEX(dex string) error {
	return apierror.Newf(CodeUnsupportedRoute, "Hedgeless mode can't take %s offers; it supports Bisq, HodlHodl, Peach and RoboSats. Switch the liquidity target to hedgefull mode to take this offer.", displayVenue(dex)).
		WithStatus(http.StatusBadRequest)
}

// errHedgelessProvider explains that hedgeless mode cannot refill the pool from an exchange.
func errHedgelessProvider(provider string) error {
	return apierror.Newf(CodeUnsupportedRoute, "Hedgeless mode can't refill the liquidity pool from %s; it supports Binance, Kraken and Coinbase. Pick one of those exchanges for this trade.", displayVenue(provider)).
		WithStatus(http.StatusBadRequest)
}

// ErrNoHedgeVenue explains a hedgefull route without a hedge.
func ErrNoHedgeVenue() error {
	return apierror.New(CodeNoHedgeVenue, "Hedgefull mode needs a futures exchange to hedge this trade, but none is available. Connect an exchange with hedging enabled under Trading Accounts, or switch the liquidity target to hedgeless mode.").
		WithStatus(http.StatusConflict)
}

func displayVenue(name string) string {
	name = strings.TrimSpace(name)
	switch strings.ToLower(name) {
	case "":
		return "this venue's"
	case "hodlhodl":
		return "HodlHodl"
	case "robosats":
		return "RoboSats"
	case "bisq":
		return "Bisq"
	case "mostro":
		return "Mostro"
	case "peach", "peachbitcoin":
		return "Peach"
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// explain returns the operator message of err when it has one, else its text.
func explain(err error) string {
	if ae, ok := apierror.As(err); ok {
		return ae.Message
	}
	return err.Error()
}

// spotBuyFailed words a failed market buy. A timeout or lost connection may
// still have placed the order, so then the operator must check before retrying.
func spotBuyFailed(provider string, technical, cause error) error {
	if errors.Is(cause, cexaccount.ErrSpotNotSubmitted) {
		return apierror.Wrapf(technical, CodeSpotBuyFailed, "No spot order was submitted to %s. %s", provider, explain(cause)).
			WithStatus(http.StatusConflict).WithLeg(LegSpot)
	}
	if errors.Is(cause, cexaccount.ErrSpotRefused) {
		return apierror.Wrapf(technical, CodeSpotBuyFailed, "%s refused the spot order, so nothing was bought and no funds moved. Reason: %s", provider, explain(cause)).
			WithStatus(http.StatusConflict).WithLeg(LegSpot)
	}
	if errors.Is(cause, cexaccount.ErrSpotNotFilled) {
		return apierror.Wrapf(technical, CodeSpotBuyFailed,
			"%s closed the spot order without buying anything. The price probably rose above your limit. No funds moved, so you can start a new trade.", provider).
			WithStatus(http.StatusConflict).WithLeg(LegSpot)
	}
	if errors.Is(cause, context.DeadlineExceeded) || apierror.IsUnreachable(cause) {
		return apierror.Wrapf(technical, CodeSpotBuyFailed,
			"%s didn't answer the spot buy in time, so the order may or may not have been placed. Check %s's order history before retrying. Reason: %s", provider, provider, explain(cause)).
			WithStatus(http.StatusGatewayTimeout).WithLeg(LegSpot)
	}
	return apierror.Wrapf(technical, CodeSpotBuyFailed,
		"Buying BTC on %s failed, so no hedge or withdrawal was started: %s", provider, explain(cause)).
		WithStatus(http.StatusBadGateway).WithLeg(LegSpot)
}

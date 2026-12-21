package cex

import (
	"encoding/json"
	"errors"
)

// ErrFuturesOrderNotFound reports that the venue definitively has no record of
// the queried order id: the placement never landed. Callers may treat this as
// proof of non-placement — but only when the venue's order records are
// long-lived (Binance/Coinbase). Kraken Futures only reports open orders and
// fills from the last few seconds, so its client must never return this
// sentinel from a bare absence; it returns an ambiguity error instead.
var ErrFuturesOrderNotFound = errors.New("futures order not found on venue")

// FuturesOrderResult is the normalized result returned by any futures PlaceOrder call.
type FuturesOrderResult struct {
	Venue      string          `json:"venue"`
	Instrument string          `json:"instrument"`
	Side       string          `json:"side"`
	OrderID    string          `json:"order_id"`
	// ClientOrderID echoes the per-trade idempotency key the caller supplied at
	// placement. It is persisted with the trade so a timed-out placement can be
	// reconciled by id instead of by aggregate position size.
	ClientOrderID string          `json:"client_order_id,omitempty"`
	Status        string          `json:"status"`
	Raw           json.RawMessage `json:"raw,omitempty"`
}

// FuturesOrderStatus is the normalized, order-level state of one futures order,
// used to reconcile an ambiguous placement (timeout / lost confirmation) and to
// attribute fills to the trade that placed them.
type FuturesOrderStatus struct {
	Venue      string  `json:"venue"`
	Instrument string  `json:"instrument"`
	OrderID    string  `json:"order_id"`
	// ClientOrderID is the venue-echoed idempotency key, when the venue returns it.
	ClientOrderID string `json:"client_order_id,omitempty"`
	// Side is the normalized trade side ("short"|"long"), when reported.
	Side string `json:"side,omitempty"`
	// Status is the normalized order status: "filled", "open",
	// "partially_filled", "cancelled", "rejected" or "expired".
	Status string `json:"status"`
	// FilledBTC is the cumulative filled size in BTC for this order id only.
	FilledBTC float64 `json:"filled_btc"`
}

// HedgePositionUpdate is one normalized snapshot of a perpetual hedge position,
// translated from each venue's native feed. Prices/PnL/margin are in Currency
// (the venue's quote currency, typically USD).
type HedgePositionUpdate struct {
	Venue            string  `json:"venue"`      // kraken_futures|binance_futures|coinbase_futures
	Instrument       string  `json:"instrument"` // PI_XBTUSD|BTCUSDT|BTC-PERP
	Side             string  `json:"side"`       // long|short|flat
	SizeBTC          float64 `json:"size_btc"`
	EntryPrice       float64 `json:"entry_price"`
	MarkPrice        float64 `json:"mark_price"`
	LiquidationPrice float64 `json:"liquidation_price,omitempty"`
	UnrealizedPnL    float64 `json:"unrealized_pnl"`
	Margin           float64 `json:"margin"`
	FundingRate      float64 `json:"funding_rate,omitempty"`
	Currency         string  `json:"currency"`
	UpdatedAt        string  `json:"updated_at"`      // RFC3339
	Connected        bool    `json:"connected"`       // upstream feed health
	Error            string  `json:"error,omitempty"` // last upstream error, if any
}

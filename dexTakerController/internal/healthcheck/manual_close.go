package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"dexTakerController/internal/db"
)

// ErrHedgeNotFlat means a trade may still have futures exposure.
var ErrHedgeNotFlat = errors.New("hedge is not proven closed")

// manualCloseSettleTime is how long an unreadable hedge order may still reach
// the venue. They are market orders, so an older one shows in the position.
const manualCloseSettleTime = 10 * time.Minute

// VerifyHedgeFlat checks read-only that no futures position or working hedge
// order of tx is left, including orders whose placement was never confirmed.
// It must pass before an operator can close a parked trade by hand, because
// nothing watches the hedge afterwards.
func (h *HealthChecker) VerifyHedgeFlat(ctx context.Context, tx *db.Transaction) error {
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHedgeNotFlat, err)
	}
	if meta.RefundHedge == nil && hedgeCloseVerified(tx) {
		return nil
	}
	recorded, err := hedgeOpenLegOf(tx)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHedgeNotFlat, err)
	}
	attempts := append(append([]db.HedgeAttemptMeta{}, meta.HedgeAttempts...), meta.HedgeCloseAttempts...)
	if meta.RefundHedge != nil {
		attempts = append(attempts, db.HedgeAttemptMeta{ClientOrderID: meta.RefundHedge.ClientOrderID, OrderID: meta.RefundHedge.OrderID, At: meta.RefundHedge.StartedAt.Format(time.RFC3339Nano)})
	}
	if recorded == nil && len(attempts) == 0 {
		return nil // never hedged
	}
	if h == nil || h.hedge == nil {
		return fmt.Errorf("%w: the hedge venue is not connected", ErrHedgeNotFlat)
	}

	fallback := hedgeOpenLeg{}
	if recorded != nil {
		fallback = *recorded
	} else if len(meta.TradeflowOrder) > 0 {
		// Field names as tradeflow.Order stores them.
		var order struct {
			Venue      string                   `json:"HedgeVenue"`
			Instrument string                   `json:"HedgeInstrument"`
			Account    *db.HedgeAccountIdentity `json:"hedge_account"`
		}
		if err := json.Unmarshal(meta.TradeflowOrder, &order); err != nil {
			return fmt.Errorf("%w: order snapshot: %v", ErrHedgeNotFlat, err)
		}
		fallback = hedgeOpenLeg{venue: order.Venue, instrument: order.Instrument, account: order.Account}
	}
	legs := map[string]*hedgeOpenLeg{}
	add := func(leg hedgeOpenLeg) (*hedgeOpenLeg, error) {
		if strings.TrimSpace(leg.venue) == "" {
			return nil, fmt.Errorf("%w: a hedge order has no recorded venue", ErrHedgeNotFlat)
		}
		var account db.HedgeAccountIdentity
		if leg.account != nil {
			account = *leg.account
		}
		legs[fmt.Sprintf("%s|%s|%+v", leg.venue, leg.instrument, account)] = &leg
		return &leg, nil
	}
	if recorded != nil {
		if _, err := add(*recorded); err != nil {
			return err
		}
	}
	for _, a := range attempts {
		leg := fallback
		if a.Venue != "" {
			leg.venue = a.Venue
		}
		if a.Instrument != "" {
			leg.instrument = a.Instrument
		}
		if a.Account.IsPinned() {
			leg.account = a.Account
		}
		used, err := add(leg)
		if err != nil {
			return err
		}
		// Some venues cannot look up old orders any more. A flat position covers
		// those, but a recent or working order could still change it.
		status, err := h.queryHedgeLegOrder(ctx, used, a.OrderID, a.ClientOrderID)
		if err != nil || status == nil {
			if at, parseErr := time.Parse(time.RFC3339Nano, a.At); parseErr == nil && h.nowTime().Sub(at) < manualCloseSettleTime {
				return fmt.Errorf("%w: order %s on %s cannot be read yet, try again after %s", ErrHedgeNotFlat,
					a.ClientOrderID, used.venue, at.Add(manualCloseSettleTime).UTC().Format("15:04 UTC"))
			}
			continue
		}
		switch strings.ToLower(strings.TrimSpace(status.Status)) {
		case "new", "pending", "open", "partially_filled":
			return fmt.Errorf("%w: order %s on %s is still working", ErrHedgeNotFlat, a.ClientOrderID, used.venue)
		}
	}
	for _, leg := range legs {
		live, err := h.liveHedgeLegPosition(ctx, leg)
		if err != nil {
			return fmt.Errorf("%w: cannot read the %s position: %v", ErrHedgeNotFlat, leg.venue, err)
		}
		if live == nil {
			return fmt.Errorf("%w: cannot read the %s position", ErrHedgeNotFlat, leg.venue)
		}
		if !hedgeLiveFlat(live) {
			return fmt.Errorf("%w: %s still shows a %s position of %.8f BTC", ErrHedgeNotFlat, leg.venue, live.Side, live.SizeBTC)
		}
	}
	return nil
}

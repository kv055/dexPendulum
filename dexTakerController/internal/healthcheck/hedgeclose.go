// Hedge-close settlement gate: a DEX release must never mark the transaction
// complete while the futures hedge is still open.
//
// The spot BTC leaves our control at DEX release, but the counter-hedge
// (typically a futures short opened beside the spot buy) keeps accruing
// funding and price exposure until it is closed. Marking the row complete on
// DEX-side evidence alone strands that short with no owner — the dashboard
// reports done while real money keeps bleeding.
//
// completeReleasedTransaction therefore gates TransactionComplete on a
// durably closed, reconciled-flat hedge:
//
//   - close orders are always reduce-only, so a close can only shrink the
//     position, never grow or flip it — even when the requested size
//     overshoots the live position;
//   - every close attempt's client order id is persisted BEFORE the order is
//     sent, so a timed-out or crashed close is reconciled by id on the next
//     tick instead of being blindly re-placed (recovery/resume);
//   - completion requires order-level proof (this trade's close fills cover
//     the open size) or a live venue read showing no exposure left on the
//     open side (residual monitor). Aggregate size alone never proves OUR
//     close filled — the instrument is shared with other trades — but an
//     aggregate-flat read proves no exposure of ours remains, however it got
//     there.
//
// Hedgeless rows and rows with no recorded hedge open carry no hedge and
// complete on DEX evidence alone, as before.
package healthcheck

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
)

// hedgeCloseSource executes and observes futures hedge closes. Satisfied by
// *cexaccount.Service; declared here so healthcheck depends only on what the
// settlement gate needs.
type hedgeCloseSource interface {
	CloseHedge(ctx context.Context, venue, side string, btcNotional float64, clientOrderID string) (*cexaccount.HedgeCloseResult, error)
	QueryHedgeOrder(ctx context.Context, venue, orderID, clientOrderID string) (*cexaccount.HedgeOrderStatus, error)
	LiveHedgePosition(ctx context.Context, venue string) (*cexaccount.HedgeSnapshot, error)
}

const (
	// hedgeCloseFlatDustBTC is the residual at or below which a hedge counts
	// as flat: one satoshi. Anything above it is real exposure that must be
	// closed (or explicitly reviewed) before the transaction completes.
	hedgeCloseFlatDustBTC = 1e-8
	// hedgeCloseConfirmAttempts/hedgeCloseConfirmInterval bound the post-place
	// fill check: a market close should be visible on the venue almost
	// immediately, so a few quick polls separate propagation lag from a
	// genuinely unconfirmed close. Anything still unproven when the budget is
	// exhausted is reconciled from the durable attempt log on later ticks.
	hedgeCloseConfirmAttempts = 4
	hedgeCloseConfirmInterval = 500 * time.Millisecond
)

// hedgeOpenLeg is the recorded futures hedge a settlement must unwind.
type hedgeOpenLeg struct {
	venue   string
	side    string // open side: "short" (bid) or "long" (ask)
	sizeBTC float64
}

// hedgeCloseDetails is the audit record persisted to
// CexCounterPositionCloseDetails once the close is verified.
type hedgeCloseDetails struct {
	Venue       string   `json:"venue"`
	OpenSide    string   `json:"open_side"`
	CloseSide   string   `json:"close_side"`
	OpenSizeBTC float64  `json:"open_size_btc"`
	ClosedBTC   float64  `json:"closed_btc"`
	ResidualBTC float64  `json:"residual_btc"`
	Proof       string   `json:"proof"`
	OrderIDs    []string `json:"order_ids,omitempty"`
	LiveSide    string   `json:"live_side,omitempty"`
	LiveSizeBTC float64  `json:"live_size_btc,omitempty"`
	VerifiedAt  string   `json:"verified_at"`
}

// completeReleasedTransaction marks a DEX-verified row complete — but only
// after its futures hedge is durably closed and verified flat. It returns nil
// without completing while the close is still in flight; the next tick
// resumes from the durable close-attempt log.
func (h *HealthChecker) completeReleasedTransaction(ctx context.Context, tx *db.Transaction) error {
	closed, err := h.ensureHedgeClosed(ctx, tx)
	if err != nil {
		return err
	}
	if !closed {
		return nil
	}
	tx.SetStatus(db.StatusDexPositionReleased, "")
	tx.TransactionComplete = true
	if err := h.repo.UpdateTransaction(tx); err != nil {
		tx.TransactionComplete = false
		return fmt.Errorf("persist completion: %w", err)
	}
	return nil
}

// ensureHedgeClosed drives the durable hedge-close lifecycle for a released
// row. It reports whether the trade's hedge exposure is reconciled flat and
// the row may complete. A false with a nil error means the close is in flight
// or parked for review: progress (if any) is already persisted and the next
// tick resumes it.
func (h *HealthChecker) ensureHedgeClosed(ctx context.Context, tx *db.Transaction) (bool, error) {
	leg, err := hedgeOpenLegOf(tx)
	if err != nil {
		return false, h.parkHedgeClose(ctx, tx, "hedge_close_unusable", "hedge close needs review: "+err.Error())
	}
	if leg == nil {
		return true, nil // no hedge to unwind
	}
	if h.hedge == nil {
		return false, fmt.Errorf("hedge close is not configured")
	}

	closed, pending, working := h.reconcileCloseFills(ctx, leg, hedgeCloseAttemptsOf(tx))
	if working {
		// Even a flat snapshot cannot terminate a still-working order. Its
		// remaining quantity could consume another trade's hedge later.
		return false, nil
	}
	if hedgeResidualFlat(leg.sizeBTC - closed) {
		h.recordCloseProof(tx, leg, closed, "order_fills", h.bestEffortLive(ctx, leg.venue))
		if err := h.repo.UpdateTransaction(tx); err != nil {
			return false, fmt.Errorf("persist hedge close verification: %w", err)
		}
		return true, nil
	}

	live, liveErr := h.hedge.LiveHedgePosition(ctx, leg.venue)
	if liveErr == nil && hedgeLiveFlatFor(live, leg.side) {
		h.recordCloseProof(tx, leg, closed, "live_flat", live)
		if err := h.repo.UpdateTransaction(tx); err != nil {
			return false, fmt.Errorf("persist hedge close verification: %w", err)
		}
		return true, nil
	}

	if pending {
		// A logged close may have filled an unknown amount: placing another
		// one now could close another trade's position on the shared
		// instrument. Park for review instead of re-placing blindly.
		return false, h.parkHedgeClose(ctx, tx, "hedge_close_ambiguous", "hedge close outcome is unconfirmed while exposure remains; parked for review without retry")
	}

	// Size the close from our own reconciled residual, capped by the live
	// position when the venue reports less than we think is left: the
	// difference was already removed (partial open fill, another trade's
	// close, manual intervention) and a reduce-only order can only fill up to
	// the live position anyway.
	size := leg.sizeBTC - closed
	if liveErr == nil && live != nil && strings.EqualFold(strings.TrimSpace(live.Side), leg.side) && live.SizeBTC < size {
		size = live.SizeBTC
	}
	if size <= hedgeCloseFlatDustBTC {
		h.recordCloseProof(tx, leg, closed, "live_flat", live)
		if err := h.repo.UpdateTransaction(tx); err != nil {
			return false, fmt.Errorf("persist hedge close verification: %w", err)
		}
		return true, nil
	}

	if err := h.placeHedgeClose(ctx, tx, leg, size); err != nil {
		var park *hedgeClosePark
		if errors.As(err, &park) {
			return false, h.parkHedgeClose(ctx, tx, park.kind, park.reason)
		}
		return false, err
	}

	// The just-placed close was given a moment to fill; reconcile everything
	// uniformly before deciding.
	closed, _, working = h.reconcileCloseFills(ctx, leg, hedgeCloseAttemptsOf(tx))
	if working {
		// Even a flat snapshot cannot terminate a still-working order. Its
		// remaining quantity could consume another trade's hedge later.
		return false, nil
	}
	if hedgeResidualFlat(leg.sizeBTC - closed) {
		h.recordCloseProof(tx, leg, closed, "order_fills", h.bestEffortLive(ctx, leg.venue))
		if err := h.repo.UpdateTransaction(tx); err != nil {
			return false, fmt.Errorf("persist hedge close verification: %w", err)
		}
		return true, nil
	}
	if live, liveErr := h.hedge.LiveHedgePosition(ctx, leg.venue); liveErr == nil && hedgeLiveFlatFor(live, leg.side) {
		h.recordCloseProof(tx, leg, closed, "live_flat", live)
		if err := h.repo.UpdateTransaction(tx); err != nil {
			return false, fmt.Errorf("persist hedge close verification: %w", err)
		}
		return true, nil
	}
	return false, nil
}

// hedgeClosePark is a non-error park: the close cannot proceed without an
// operator, the row is flagged, and the tick ends quietly.
type hedgeClosePark struct {
	kind   string
	reason string
}

func (e *hedgeClosePark) Error() string { return e.reason }

// parkHedgeClose flags the row for review and alerts once, returning nil so
// the tick ends quietly and retries (without spamming) on later ticks.
func (h *HealthChecker) parkHedgeClose(ctx context.Context, tx *db.Transaction, kind, reason string) error {
	tradeID := ""
	if meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation); err == nil {
		tradeID = meta.ContractID()
	}
	if tradeID == "" {
		tradeID = fmt.Sprintf("tx-%d", tx.ID)
	}
	detail := fmt.Sprintf("tx=%d status=%s %s", tx.ID, tx.Status, reason)
	_ = h.flagForReview(ctx, tx, "Hedge close needs review")
	return h.notifyAnomalyOnce(ctx, tx, tradeID, kind, "hedge close needs review", detail)
}

// reconcileCloseFills totals the proven fills of this trade's logged close
// orders. Unqueryable attempts (Kraken only keeps seconds-old orders,
// transport failures) contribute nothing and set pending; callers fall back
// to the live residual read instead of treating an absence as a zero.
func (h *HealthChecker) reconcileCloseFills(ctx context.Context, leg *hedgeOpenLeg, attempts []db.HedgeAttemptMeta) (closedBTC float64, pending, working bool) {
	closeSide := hedgeCloseSide(leg.side)
	for _, attempt := range attempts {
		if strings.TrimSpace(attempt.ClientOrderID) == "" && strings.TrimSpace(attempt.OrderID) == "" {
			pending = true
			continue
		}
		status, qerr := h.hedge.QueryHedgeOrder(ctx, leg.venue, attempt.OrderID, attempt.ClientOrderID)
		if qerr != nil || status == nil {
			pending = true
			continue
		}
		if s := strings.TrimSpace(status.Side); s != "" && !strings.EqualFold(s, closeSide) {
			pending = true // wrong side on our own close id: do not attribute
			continue
		}
		switch strings.ToLower(strings.TrimSpace(status.Status)) {
		case "new", "pending", "open", "partially_filled":
			working = true
		case "filled":
			closedBTC += status.FilledBTC
		case "cancelled", "canceled", "rejected", "expired":
			closedBTC += status.FilledBTC // usually zero; a capped reduce-only may still have filled partly
		default:
			pending = true // unknown: may yet fill
		}
	}
	return closedBTC, pending, working
}

// placeHedgeClose logs one reduce-only close attempt durably BEFORE sending
// it, places the order, and gives the venue a moment to fill. A placement
// error is reconciled by id: a proven fill is attributed (no duplicate), a
// terminal cancellation permits a residual close next tick, and anything ambiguous
// parks for review — never a blind re-place.
func (h *HealthChecker) placeHedgeClose(ctx context.Context, tx *db.Transaction, leg *hedgeOpenLeg, sizeBTC float64) error {
	attempts := hedgeCloseAttemptsOf(tx)
	attempt := len(attempts) + 1
	for _, a := range attempts {
		if a.Attempt >= attempt {
			attempt = a.Attempt + 1
		}
	}
	clientID := hedgeCloseClientOrderID(tx.ID, attempt)
	if err := h.recordHedgeCloseAttempt(tx, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: leg.venue}); err != nil {
		return fmt.Errorf("hedge close attempt %d not logged (client_order_id=%s): %v; parked without placing", attempt, clientID, err)
	}

	res, err := h.hedge.CloseHedge(ctx, leg.venue, hedgeCloseSide(leg.side), sizeBTC, clientID)
	if err != nil {
		return h.reconcileCloseError(ctx, tx, leg, attempt, clientID, err)
	}
	if res == nil || strings.TrimSpace(res.OrderID) == "" {
		return &hedgeClosePark{kind: "hedge_close_no_receipt", reason: fmt.Sprintf("hedge close attempt %d returned no order id on %s (client_order_id=%s); parked for review", attempt, leg.venue, clientID)}
	}
	_ = h.recordHedgeCloseAttempt(tx, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: leg.venue, OrderID: strings.TrimSpace(res.OrderID)})
	h.confirmCloseFill(ctx, leg, clientID, res.OrderID)
	return nil
}

// reconcileCloseError resolves a failed close placement by id.
func (h *HealthChecker) reconcileCloseError(ctx context.Context, tx *db.Transaction, leg *hedgeOpenLeg, attempt int, clientID string, placeErr error) error {
	status, qerr := h.hedge.QueryHedgeOrder(ctx, leg.venue, "", clientID)
	if qerr == nil && hedgeCloseFillProven(status, hedgeCloseSide(leg.side)) {
		_ = h.recordHedgeCloseAttempt(tx, db.HedgeAttemptMeta{Attempt: attempt, ClientOrderID: clientID, Venue: leg.venue, OrderID: strings.TrimSpace(status.OrderID)})
		return nil // attributed: the error hid an accepted close; reconcile totals it
	}
	if qerr == nil && hedgeCloseOrderDead(status) {
		return nil // proven absence: retry with a fresh id next tick
	}
	return &hedgeClosePark{kind: "hedge_close_ambiguous", reason: fmt.Sprintf("hedge close placement failed (%v) and reconciliation is inconclusive; parked for review without retry", placeErr)}
}

// confirmCloseFill polls the venue for the just-placed close's fill so a
// fast market close completes in the same tick. The result is advisory: the
// caller re-reconciles the durable log uniformly afterwards, and anything
// still unproven is picked up by later ticks (or the live-flat fallback).
func (h *HealthChecker) confirmCloseFill(ctx context.Context, leg *hedgeOpenLeg, clientOrderID, orderID string) {
	for i := 0; i < hedgeCloseConfirmAttempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(hedgeCloseConfirmInterval):
			}
		}
		status, qerr := h.hedge.QueryHedgeOrder(ctx, leg.venue, orderID, clientOrderID)
		if qerr != nil {
			continue // propagation lag or ambiguity: consume budget, reconcile later
		}
		switch strings.ToLower(strings.TrimSpace(status.Status)) {
		case "filled", "cancelled", "canceled", "rejected", "expired":
			return
		default:
			continue // still open: keep polling, then let later ticks reconcile
		}
	}
}

// recordHedgeCloseAttempt appends a close attempt to the durable log (or
// attaches the venue's order id to an already-logged client id) and persists
// the row. The client id must be on disk before the order is sent.
func (h *HealthChecker) recordHedgeCloseAttempt(tx *db.Transaction, attempt db.HedgeAttemptMeta) error {
	if strings.TrimSpace(attempt.ClientOrderID) == "" {
		return fmt.Errorf("client order id is required")
	}
	if strings.TrimSpace(attempt.At) == "" {
		attempt.At = time.Now().UTC().Format(time.RFC3339)
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	updated := false
	for i := range meta.HedgeCloseAttempts {
		if strings.EqualFold(strings.TrimSpace(meta.HedgeCloseAttempts[i].ClientOrderID), strings.TrimSpace(attempt.ClientOrderID)) {
			if strings.TrimSpace(attempt.OrderID) != "" {
				meta.HedgeCloseAttempts[i].OrderID = strings.TrimSpace(attempt.OrderID)
			}
			if strings.TrimSpace(attempt.Venue) != "" {
				meta.HedgeCloseAttempts[i].Venue = strings.TrimSpace(attempt.Venue)
			}
			updated = true
			break
		}
	}
	if !updated {
		meta.HedgeCloseAttempts = append(meta.HedgeCloseAttempts, attempt)
	}
	raw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}
	tx.DexOfferCreation = raw
	return h.repo.UpdateTransaction(tx)
}

// bestEffortLive reads the venue's live position for the close audit record.
// A failed read yields nil and never blocks a close the order fills already
// prove: the fills are the gate, the live snapshot is the residual monitor.
func (h *HealthChecker) bestEffortLive(ctx context.Context, venue string) *cexaccount.HedgeSnapshot {
	live, err := h.hedge.LiveHedgePosition(ctx, venue)
	if err != nil {
		return nil
	}
	return live
}

// recordCloseProof writes the verified close audit record onto the row (in
// memory; the caller persists it together with completion or verification).
func (h *HealthChecker) recordCloseProof(tx *db.Transaction, leg *hedgeOpenLeg, closedBTC float64, proof string, live *cexaccount.HedgeSnapshot) {
	verifiedAt := time.Now().UTC()
	if h.now != nil {
		verifiedAt = h.now().UTC()
	}
	details := hedgeCloseDetails{
		Venue:       leg.venue,
		OpenSide:    leg.side,
		CloseSide:   hedgeCloseSide(leg.side),
		OpenSizeBTC: leg.sizeBTC,
		ClosedBTC:   closedBTC,
		ResidualBTC: leg.sizeBTC - closedBTC,
		Proof:       proof,
		VerifiedAt:  verifiedAt.Format(time.RFC3339),
	}
	if details.ResidualBTC < 0 {
		details.ResidualBTC = 0
	}
	for _, a := range hedgeCloseAttemptsOf(tx) {
		if id := strings.TrimSpace(a.OrderID); id != "" {
			details.OrderIDs = append(details.OrderIDs, id)
		}
	}
	if live != nil {
		details.LiveSide = strings.ToLower(strings.TrimSpace(live.Side))
		details.LiveSizeBTC = live.SizeBTC
	}
	if raw, err := json.Marshal(details); err == nil {
		tx.CexCounterPositionCloseDetails = raw
	}
}

// hedgeOpenLegOf extracts the recorded futures hedge from the row. A nil leg
// with a nil error means the row carries no hedge (hedgeless mode, or no open
// ever recorded) and settlement completes on DEX evidence alone.
func hedgeOpenLegOf(tx *db.Transaction) (*hedgeOpenLeg, error) {
	if tx == nil {
		return nil, nil
	}
	if strings.EqualFold(strings.TrimSpace(tx.TradeMode), "hedgeless_double_collateral") {
		return nil, nil
	}
	hasOpen := len(strings.TrimSpace(string(tx.CexCounterPositionOpenDetails))) > 0 &&
		strings.TrimSpace(string(tx.CexCounterPositionOpenDetails)) != "null"
	if !hasOpen && strings.TrimSpace(string(tx.CexHedgingPosition)) == "" {
		return nil, nil
	}
	leg := &hedgeOpenLeg{}
	if hasOpen {
		var open struct {
			Venue       string  `json:"venue"`
			Side        string  `json:"side"`
			BTCNotional float64 `json:"btc_notional"`
		}
		if err := json.Unmarshal(tx.CexCounterPositionOpenDetails, &open); err != nil {
			return nil, fmt.Errorf("hedge open details are not parseable: %w", err)
		}
		leg.venue = strings.ToLower(strings.TrimSpace(open.Venue))
		leg.side = strings.ToLower(strings.TrimSpace(open.Side))
		leg.sizeBTC = open.BTCNotional
	}
	if leg.venue == "" {
		leg.venue = hedgeVenueFromCex(tx.CexHedgingPosition)
	}
	if leg.side == "" {
		leg.side = "short"
		if strings.EqualFold(strings.TrimSpace(tx.Direction), "ask") {
			leg.side = "long"
		}
	}
	if leg.side != "short" && leg.side != "long" {
		return nil, fmt.Errorf("unknown hedge side %q", leg.side)
	}
	switch leg.venue {
	case "kraken_futures", "coinbase_futures", "binance_futures":
	default:
		return nil, fmt.Errorf("unknown hedge venue %q", leg.venue)
	}
	if leg.sizeBTC <= 0 {
		leg.sizeBTC = tx.CexBitcoinAmount
	}
	if leg.sizeBTC <= 0 {
		return nil, fmt.Errorf("hedge size is unknown (open details carry no notional and no spot fill is recorded)")
	}
	return leg, nil
}

// hedgeCloseAttemptsOf loads the durable close-attempt log from a row.
func hedgeCloseAttemptsOf(tx *db.Transaction) []db.HedgeAttemptMeta {
	if tx == nil {
		return nil
	}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return nil
	}
	return meta.HedgeCloseAttempts
}

// hedgeCloseSide returns the close direction for an open side.
func hedgeCloseSide(openSide string) string {
	if strings.EqualFold(strings.TrimSpace(openSide), "long") {
		return "short"
	}
	return "long"
}

// hedgeResidualFlat reports whether the trade's own reconciled residual —
// open size minus this trade's proven close fills — is dust.
func hedgeResidualFlat(residualBTC float64) bool {
	return residualBTC <= hedgeCloseFlatDustBTC
}

// hedgeLiveFlatFor reports whether the venue's live read shows no exposure
// left on the open side: flat, on the opposite side (the open side was netted
// away), or dust. A non-flat aggregate may belong to other trades sharing the
// instrument, so it never proves OUR residual — but a flat one proves no
// exposure of ours remains, however it got there.
func hedgeLiveFlatFor(live *cexaccount.HedgeSnapshot, openSide string) bool {
	if live == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(live.Side), openSide) {
		return true
	}
	return live.SizeBTC <= hedgeCloseFlatDustBTC
}

// hedgeCloseFillProven reports whether the venue confirms a close order
// filled (fully or partly) on the expected close side.
func hedgeCloseFillProven(status *cexaccount.HedgeOrderStatus, closeSide string) bool {
	if status == nil {
		return false
	}
	if s := strings.TrimSpace(status.Side); s != "" && !strings.EqualFold(s, closeSide) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status.Status)) {
	case "filled", "partially_filled":
		return status.FilledBTC > hedgeCloseFlatDustBTC
	default:
		return false
	}
}

// hedgeCloseOrderDead reports whether the venue confirms a close order can
// never fill further.
func hedgeCloseOrderDead(status *cexaccount.HedgeOrderStatus) bool {
	if status == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status.Status)) {
	case "cancelled", "canceled", "rejected", "expired":
		return true
	default:
		return false
	}
}

// hedgeVenueFromCex maps the legacy per-trade hedging-exchange column to a
// futures venue id. Open details carry the venue directly; this covers rows
// whose open receipt predates it.
func hedgeVenueFromCex(exchange db.CexExchange) string {
	switch strings.ToLower(strings.TrimSpace(string(exchange))) {
	case "kraken":
		return "kraken_futures"
	case "coinbase":
		return "coinbase_futures"
	case "binance":
		return "binance_futures"
	default:
		return strings.ToLower(strings.TrimSpace(string(exchange)))
	}
}

// hedgeCloseClientOrderID derives the deterministic per-attempt idempotency
// key for a persisted trade's close. The "tf-<txid>-c<attempt>" form fits
// every venue (INTX allows at most 18 chars); absurdly large ids fall back to
// a deterministic compact hash of the same inputs so resumed runs reuse the
// same key. Close keys never collide with open keys ("-h").
func hedgeCloseClientOrderID(txID uint, attempt int) string {
	if txID == 0 {
		return ephemeralHedgeCloseBase() + fmt.Sprintf("-c%d", attempt)
	}
	id := fmt.Sprintf("tf-%d-c%d", txID, attempt)
	if len(id) <= 18 {
		return id
	}
	h := fnv.New64a()
	fmt.Fprintf(h, "close/%d/%d", txID, attempt)
	return fmt.Sprintf("cx%012x", h.Sum64()&0xffffffffffff)
}

// ephemeralHedgeCloseBase mints a unique-per-invocation key base for closes
// without a persisted row id.
func ephemeralHedgeCloseBase() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("c0-%x", uint32(time.Now().UnixNano()))
	}
	return "c0-" + hex.EncodeToString(b[:])
}

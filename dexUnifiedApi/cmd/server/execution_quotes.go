package main

import (
	"commons/apierror"
	"commons/tradecost"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type executionQuoteRequest struct {
	OfferDBID     int64  `json:"offer_db_id"`
	OfferID       string `json:"offer_id"`
	Exchange      string `json:"exchange"`
	CoordinatorID string `json:"venue_coordinator_id"`
	Amount        string `json:"amount"`
	Unit          string `json:"unit"`
	PaymentMethod string `json:"payment_method"`
}

type executionQuoteResponse struct {
	QuoteID       string         `json:"quote_id"`
	ExpiresAt     string         `json:"expires_at"`
	CoordinatorID string         `json:"venue_coordinator_id,omitempty"`
	OfferID       string         `json:"offer_id"`
	PaymentMethod string         `json:"payment_method"`
	FiatAmount    float64        `json:"fiat_amount"`
	BTCAmount     float64        `json:"btc_amount"`
	MaxBondSat    int64          `json:"max_bond_sat"`
	MaxEscrowSat  int64          `json:"max_escrow_sat"`
	BondFeeSat    int64          `json:"bond_fee_sat"`
	EscrowFeeSat  int64          `json:"escrow_fee_sat"`
	ResolvedRoute *resolvedRoute `json:"resolved_route"`
	Executable    bool           `json:"executable"`
	BlockedReason string         `json:"blocked_reason,omitempty"`
}

func handleExecutionQuotes(w http.ResponseWriter, r *http.Request) {
	var req executionQuoteRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		apiFail(w, http.StatusBadRequest, "invalid_request", "The quote request couldn't be read. Reload the page and try again.")
		return
	}
	unit := strings.ToLower(strings.TrimSpace(req.Unit))
	if unit != "btc" && unit != "fiat" {
		apiFail(w, http.StatusBadRequest, "invalid_amount", "Choose BTC or fiat as the amount unit.")
		return
	}
	amount, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(req.Amount), ",", "."), 64)
	if err != nil || amount <= 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
		apiFail(w, http.StatusBadRequest, "invalid_amount", "Enter an amount greater than zero, for example 0.005 or 150.")
		return
	}
	offer := hub.offerByIdentity(req.OfferDBID, req.Exchange, req.OfferID, req.CoordinatorID)
	if offer == nil {
		apiFail(w, http.StatusNotFound, "offer_not_live", "This offer is no longer in the live order book (it was taken, cancelled or expired). Pick another offer.")
		return
	}
	if strings.EqualFold(offer.Exchange, "robosats") && strings.TrimSpace(offer.VenueCoordinatorID) == "" {
		apiFail(w, http.StatusConflict, "offer_incomplete", "This RoboSats offer doesn't have its coordinator yet, so it can't be priced. Wait for the next order-book refresh (about a minute) and try again.")
		return
	}
	paymentMethod := strings.TrimSpace(req.PaymentMethod)
	if paymentMethod == "" && len(offer.PaymentMethods) == 1 {
		paymentMethod = offer.PaymentMethods[0]
	}
	if paymentMethod == "" {
		apiFail(w, http.StatusBadRequest, "payment_method_required", "This offer accepts several payment methods. Choose one before requesting a quote.")
		return
	}
	if !slices.Contains(offer.PaymentMethods, paymentMethod) {
		apiFail(w, http.StatusConflict, "payment_method_changed", "This payment method is no longer offered.")
		return
	}
	nativeID := ""
	if offer.OfferID != nil {
		nativeID = *offer.OfferID
	}
	if nativeID == "" {
		apiFail(w, http.StatusConflict, "offer_incomplete", "This offer doesn't have its venue order ID yet, so it can't be priced. Wait for the next order-book refresh and try again.")
		return
	}
	if req.OfferID != "" && req.OfferID != nativeID || req.Exchange != "" && !strings.EqualFold(req.Exchange, offer.Exchange) || req.CoordinatorID != "" && req.CoordinatorID != offer.VenueCoordinatorID {
		apiFail(w, http.StatusConflict, "offer_changed", "This offer changed in the order book since you opened it. Close it and open it again from the list.")
		return
	}
	var native *roboNativeTerms
	if strings.EqualFold(offer.Exchange, "robosats") {
		if !strings.EqualFold(offer.Direction, "bid") {
			apiFail(w, http.StatusConflict, "unsupported_route", "Only RoboSats offers where the maker buys bitcoin can be taken; this one sells bitcoin.")
			return
		}
		req.Amount, req.Unit = strings.ReplaceAll(strings.TrimSpace(req.Amount), ",", "."), unit
		native, err = loadRoboNativeTerms(r.Context(), req, offer, paymentMethod)
		if err != nil {
			writeAPIError(w, http.StatusConflict, err)
			return
		}
		// The UI selects a namespaced listing. Execution and recovery use the
		// verified native number paired with the coordinator from that listing.
		nativeID = native.OrderID
	}

	offerPrice := offer.Price
	if native != nil {
		offerPrice, err = strconv.ParseFloat(native.Price, 64)
	}
	if err != nil || offerPrice <= 0 || math.IsNaN(offerPrice) || math.IsInf(offerPrice, 0) {
		apiFail(w, http.StatusConflict, "offer_price_unavailable", "This offer has no usable price right now. Wait for the next order-book refresh and try again.")
		return
	}
	var btcAmount, fiatAmount float64
	if unit == "fiat" {
		fiatAmount = tradecost.Round2(amount)
		btcAmount = tradecost.Round8(fiatAmount / offerPrice)
	} else {
		btcAmount = tradecost.Round8(amount)
		fiatAmount = tradecost.Round2(btcAmount * offerPrice)
	}
	if native != nil {
		fiatAmount, err = strconv.ParseFloat(native.FiatAmount, 64)
		if err != nil || fiatAmount <= 0 || math.IsInf(fiatAmount, 0) || math.IsNaN(fiatAmount) {
			apiFail(w, http.StatusConflict, "robosats_terms_changed", "RoboSats returned an unusable fiat amount for this offer. Try again; if it keeps happening, pick another offer.")
			return
		}
		btcAmount = float64(native.PrincipalSat) / 1e8
		// Native validation has already checked exact fiat limits; snapshot BTC
		// limits can be stale when the coordinator's floating price changes.
		offer.BTCMin, offer.BTCMax, offer.FiatMin, offer.FiatMax = nil, nil, nil, nil
		pct, _ := strconv.ParseFloat(native.BondPercent, 64)
		// RoboSats bond_percent is expressed as a percentage (e.g. "3" for 3%),
		// while offer.SecurityDepositPct and tradecost expect a fraction (0.03).
		pct /= 100
		offer.SecurityDepositPct = &pct
	}
	sized, reason := checkOfferAmountLimits(offer, sizedAmount{BTC: btcAmount, Fiat: fiatAmount}, offerPrice)
	if reason != "" {
		apiFail(w, http.StatusBadRequest, "amount_out_of_range", reason)
		return
	}
	btcAmount, fiatAmount = sized.BTC, sized.Fiat

	amountChanged := (unit == "btc" && amount != btcAmount) || (unit == "fiat" && amount != fiatAmount)
	if native != nil && unit == "btc" {
		// RoboSats prices and takes orders in 2-decimal fiat, so a BTC input
		// round-trips through fiat (amount * offerPrice -> 2 decimals -> ceil sats).
		// Accept exact 8-decimal BTC inputs whose round-tripped fiat matches
		// within one fiat cent and whose satoshi count stays within one cent + 2 sats.
		expectedFiat := tradecost.Round2(amount * offerPrice)
		maxRoundTripBTC := (0.01 / offerPrice) + 2e-8
		amountChanged = tradecost.Round8(amount) != amount ||
			math.Abs(fiatAmount-expectedFiat) > 0.01+1e-9 ||
			math.Abs(btcAmount-amount) > maxRoundTripBTC
	}
	if amountChanged {
		apiFail(w, http.StatusConflict, "amount_changed", "The venue cannot execute the exact amount entered. Check the amount and precision.")
		return
	}
	if strings.EqualFold(offer.Exchange, "mostro") && math.Trunc(fiatAmount) != fiatAmount {
		apiFail(w, http.StatusBadRequest, "invalid_amount", "Mostro needs a whole fiat amount.")
		return
	}
	settings := hub.snapshotRoutingSettings()
	now := time.Now().UTC()
	seen, seenErr := parseOfferSeen(offer.LastSeen)
	if seenErr != nil || now.Sub(seen) > 5*time.Minute || seen.After(now.Add(10*time.Second)) {
		apiFail(w, http.StatusConflict, "offer_stale", "The order book has no recent observation of this offer. Refresh it before trading.")
		return
	}
	if settings.SnapshotRevision <= 0 || settings.ConfigVersion <= 0 || settings.AmountFiat == nil || *settings.AmountFiat <= 0 ||
		!strings.EqualFold(settings.FiatCurrency, offer.FiatCurrency) || settings.TargetDirection != "bid" || marketSideForOffer(offer.Direction) != "bid" ||
		(settings.TradeMode != tradecost.TradeModeHedgelessDoubleCollateral && settings.TradeMode != tradecost.TradeModeHedgefullSingleCollateral) ||
		offer.ReferencePrice <= 0 || math.IsNaN(offer.ReferencePrice) || math.IsInf(offer.ReferencePrice, 0) || btcAmount <= 0 || fiatAmount <= 0 ||
		btcAmount*offer.ReferencePrice > *settings.AmountFiat+1e-8 {
		apiFail(w, http.StatusConflict, "unsupported_route", "The offer or size is outside the current trading settings.")
		return
	}
	settings.ResolvedAt = now.Format(time.RFC3339Nano)
	pct := computeDirectionalPremiumPct(offer.Direction, offerPrice, offer.ReferencePrice)
	if pct <= 0 {
		apiFail(w, http.StatusConflict, "non_positive_premium", "This offer has no positive premium at the current reference price.")
		return
	}
	spot, hedge := hub.capabilityExclusions()
	_, _, bd := computeNetPremiumFieldsFull(pct, btcAmount, offer.ReferencePrice, offer.Exchange, offer.Direction, 0, spot, hedge, settings.FeeTier, settings.CoupledHedge, offer.SecurityDepositPct)
	if settings.TradeMode == tradecost.TradeModeHedgelessDoubleCollateral {
		bd = tradecost.CostBreakdown{}
		if hedgeless := computeHedgelessOnlyBreakdown(pct, btcAmount, offer.ReferencePrice, offer.Exchange, offer.Direction, 0, spot, hedge, settings.FeeTier, settings.CoupledHedge, offer.SecurityDepositPct); hedgeless != nil {
			bd = *hedgeless
		}
	}
	route := resolvedRouteFromBreakdown(bd, offer.FiatCurrency, settings)
	if route != nil {
		route.FiatAmount = fiatAmount
		route.BTCAmount = btcAmount
		route.CEXWithdrawalFeeBTC = bd.WithdrawalFeeBTC
	}
	// Guard the float->satoshi conversions: an out-of-range float would
	// otherwise wrap int64 and persist a corrupt bond/escrow amount.
	bondBTC := bd.Capital.SecurityDepositBTC
	if math.IsNaN(bondBTC) || math.IsInf(bondBTC, 0) || bondBTC < 0 || bondBTC > 21_000_000 || btcAmount > 21_000_000 {
		apiFail(w, http.StatusBadRequest, "invalid_amount", "That amount is larger than all bitcoin in existence. Check the amount and its unit (BTC or fiat).")
		return
	}
	maxBond := int64(math.Ceil(math.Max(0, bondBTC) * 1e8))
	maxEscrow := int64(math.Round(btcAmount * 1e8))
	if strings.EqualFold(offer.Exchange, "mostro") && bd.DexFeeBTC > 0 {
		// Mostro's seller hold invoice charges principal + ceil(principal * fee/2).
		// Include the estimated seller fee in both MaxEscrowSat and
		// RequiredBTCLiquidity so budget validation and CEX spot sizing cover it.
		// DexFeeBTC is rounded to the nearest satoshi, so one more covers the ceil.
		maxEscrow += int64(math.Round(bd.DexFeeBTC*1e8)) + 1
		if route != nil {
			route.RequiredBTCLiquidity = float64(maxBond+maxEscrow) / 1e8
		}
	}
	if native != nil {
		maxBond, maxEscrow = native.MaxBondSat, native.MaxEscrowSat
		if route != nil {
			route.SecurityDepositBTC = float64(maxBond) / 1e8
			route.RequiredBTCLiquidity = float64(maxBond+maxEscrow) / 1e8
			// Preserve the route's CEX/hedge capital and reserve the native seller
			// fee difference in addition to the principal used for route selection.
			extra := math.Max(0, float64(maxEscrow-native.PrincipalSat)/1e8-bd.DexFeeBTC)
			route.RequiredCapital += extra * offer.ReferencePrice
			route.TotalCostBTC += extra
			route.TotalCostPercent += extra / btcAmount * 100
			route.CostInputs.DEXFeeBTC += extra
		}
	}
	if route != nil {
		route.NetPremiumPercent = executionNetPremium(route)
		if route.NetPremiumPercent <= 0 || math.IsNaN(route.NetPremiumPercent) || math.IsInf(route.NetPremiumPercent, 0) {
			apiFail(w, http.StatusConflict, "non_positive_premium", "The quoted proceeds do not cover the estimated costs.")
			return
		}
	}
	if maxEscrow <= 0 {
		apiFail(w, http.StatusBadRequest, "invalid_amount", "This amount is too small to put anything in escrow. Enter a larger amount.")
		return
	}
	bondFee, escrowFee := int64(0), int64(0)
	if route != nil && route.RoutingFeeAllowanceSat > 0 {
		total := route.RoutingFeeAllowanceSat
		if maxBond <= 0 {
			escrowFee = total
		} else {
			// Allocate routing fee headroom proportionally to bond vs escrow size
			// (bond is typically ~3% of escrow) instead of 50/50, so the much
			// larger escrow hold invoice is not starved of routing fee budget.
			bondFee = int64(math.Ceil(float64(total) * float64(maxBond) / float64(maxBond+maxEscrow)))
			if bondFee < 10 && total > 20 {
				bondFee = 10
			}
			if bondFee > total/2 {
				bondFee = total / 2
			}
			escrowFee = total - bondFee
		}
	}
	expires := now.Add(time.Minute)
	if limit := seen.Add(5 * time.Minute); limit.Before(expires) {
		expires = limit
	}
	var nativeJSON any
	if native != nil {
		if native.ExpiresAt.Add(-30 * time.Second).Before(expires) {
			expires = native.ExpiresAt.Add(-30 * time.Second)
		}
		raw, _ := json.Marshal(native)
		nativeJSON = string(raw)
	}
	if strings.EqualFold(offer.Exchange, "mostro") {
		// ProtocolVersion may be 0 when wiped by migration 20260913162653;
		// mostro.Manager.preflight resolves the live protocol_version from the
		// signed kind 38385 node event before sending any command.
		if offer.VenueNodePubKey == "" || offer.SourceEventID == "" || offer.ProtocolVersion < 0 {
			apiFail(w, http.StatusConflict, "offer_incomplete", "Mostro listing identity is incomplete.")
			return
		}
		raw, err := json.Marshal(map[string]any{"venue_node_pubkey": offer.VenueNodePubKey, "source_event_id": offer.SourceEventID, "protocol_version": offer.ProtocolVersion})
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, err)
			return
		}
		nativeJSON = string(raw)
	}
	if !expires.After(time.Now()) {
		apiFail(w, http.StatusConflict, "quote_expired", "The quote expired before confirmation.")
		return
	}
	routeJSON, err := json.Marshal(route)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err)
		return
	}
	var quoteID string
	if db == nil {
		apiFail(w, http.StatusServiceUnavailable, "quotes_unavailable", "Quotes can't be saved because the Unified API has no database connection. Check the Postgres container and the Unified API log.")
		return
	}
	err = db.QueryRowContext(r.Context(), `INSERT INTO execution_quotes
		(id, offer_db_id, exchange, coordinator_id, offer_id, payment_method, input_unit, input_amount, fiat_amount, btc_amount, max_bond_sat, max_escrow_sat, bond_fee_sat, escrow_fee_sat, route, expires_at, native_terms)
		VALUES (gen_random_uuid(), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, ?::jsonb)
		RETURNING id::text`,
		offer.ID, strings.ToLower(offer.Exchange), nullIfBlank(offer.VenueCoordinatorID), nativeID, paymentMethod, unit, amount, fiatAmount, btcAmount, maxBond, maxEscrow, bondFee, escrowFee, string(routeJSON), expires, nativeJSON,
	).Scan(&quoteID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, apierror.Wrap(fmt.Errorf("persist execution quote: %w", err), apierror.CodeDatabase,
			"The quote couldn't be saved to the database, so it can't be confirmed. Try again; if it keeps failing, check the Postgres container."))
		return
	}
	resp := executionQuoteResponse{
		QuoteID: quoteID, ExpiresAt: expires.Format(time.RFC3339), CoordinatorID: offer.VenueCoordinatorID,
		OfferID: nativeID, PaymentMethod: paymentMethod, FiatAmount: fiatAmount, BTCAmount: btcAmount,
		MaxBondSat: maxBond, MaxEscrowSat: maxEscrow, BondFeeSat: bondFee, EscrowFeeSat: escrowFee, ResolvedRoute: route,
		Executable: route != nil,
	}
	if route == nil {
		resp.BlockedReason = noRouteReason(spot, hedge, settings.TradeMode)
	}
	writeJSON(w, resp)
}

// Evaluate actual fiat proceeds after rounding to the venue's units.
// Never round a marginal loss into a positive percentage.
func executionNetPremium(route *resolvedRoute) float64 {
	value := route.BTCAmount * route.CostInputs.ReferencePrice
	profit := route.FiatAmount - value - route.TotalCostBTC*route.CostInputs.ReferencePrice
	return math.Floor(profit/value*1e6) / 1e4
}

// The live repository formats PostgreSQL timestamps in UTC without a
// suffix. In-memory listings can also carry RFC3339 timestamps.
func parseOfferSeen(value string) (time.Time, error) {
	if seen, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return seen, nil
	}
	return time.Parse("2006-01-02 15:04:05", value)
}

func nullIfBlank(v string) any {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return v
}

func (h *LiveHub) offerByIdentity(dbID int64, exchange, offerID, coordinatorID string) *LiveOffer {
	for _, o := range h.getOffers() {
		if dbID > 0 {
			if o.ID == dbID {
				cp := o
				return &cp
			}
			continue
		}
		if strings.EqualFold(exchange, "robosats") && coordinatorID == "" {
			continue
		}
		if strings.EqualFold(o.Exchange, exchange) && o.OfferID != nil && *o.OfferID == offerID {
			if coordinatorID == "" || o.VenueCoordinatorID == coordinatorID {
				cp := o
				return &cp
			}
		}
	}
	return nil
}

func (h *LiveHub) snapshotRoutingSettings() transactionalRoutingSettings {
	settings := h.transactionalRoutingSettings()
	// The revision is assigned when the route book is built. The persisted
	// settings alone have no revision and cannot authorize execution.
	h.bookMu.RLock()
	settings.SnapshotRevision = h.bookRevision
	h.bookMu.RUnlock()
	if settings.FeeTier == "" {
		settings.FeeTier = "economic"
	}
	return settings
}

// noRouteReason explains why no exchange can carry a trade of this size.
func noRouteReason(spotExcluded, hedgeExcluded []string, tradeMode string) string {
	msg := "No exchange can carry this trade right now."
	if len(spotExcluded) > 0 {
		msg += " Buying is disabled on " + strings.Join(spotExcluded, ", ") + "."
	}
	if tradeMode != tradecost.TradeModeHedgelessDoubleCollateral && len(hedgeExcluded) > 0 {
		msg += " Hedging is disabled on " + strings.Join(hedgeExcluded, ", ") + "."
	}
	msg += " Each trade needs an exchange with spot trading"
	if tradeMode != tradecost.TradeModeHedgelessDoubleCollateral {
		msg += " and hedging"
	}
	return msg + " enabled and its fees loaded. Check the exchange permissions under Trading Accounts, then reopen the offer."
}

// formatBTCAmount prints a BTC amount without trailing zeros.
func formatBTCAmount(v float64) string {
	return strconv.FormatFloat(tradecost.Round8(v), 'f', -1, 64)
}

// apiFail answers with an operator-facing error.
func apiFail(w http.ResponseWriter, status int, code, message string) {
	writeAPIError(w, status, apierror.New(code, message))
}

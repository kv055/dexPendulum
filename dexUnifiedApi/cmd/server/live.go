package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"commons/fiat"
	"commons/tradecost"
	"dexunifiedapi/internal/lifecycle"

	"github.com/gorilla/websocket"
)

// upgrader restricts the origin to same-origin: /ws/live_offers is gated by the
// shared dashboard session cookie, so allowing any origin would let a page on
// another site open the stream with a logged-in operator's cookie (cross-site
// WebSocket hijacking). A missing Origin (non-browser clients) is allowed.
var upgrader = websocket.Upgrader{
	CheckOrigin: sameOriginWS,
}

func sameOriginWS(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// LiveOffer holds a single live offer pushed by the snapshot tool.
type LiveOffer struct {
	// ID identifies the live offer.
	ID int64 `json:"id"`
	// Exchange is the exchange value for the live offer.
	Exchange string `json:"exchange"`
	// FiatCurrency is a fiat-denominated fiat currency value.
	FiatCurrency string `json:"fiat_currency"`
	// Direction is the direction value for the live offer.
	Direction string `json:"direction"`
	// Price is the price value used by the live offer.
	Price float64 `json:"price"`
	// ReferencePrice is the same-currency BTC reference captured by the snapshot
	// worker. It is used for non-EUR offers until live CEX feeds are currency-aware.
	ReferencePrice float64 `json:"reference_price"`
	// BTCMin is a BTC-denominated btcmin value.
	BTCMin *float64 `json:"btc_min"`
	// BTCMax is a BTC-denominated btcmax value.
	BTCMax *float64 `json:"btc_max"`
	// FiatMin/FiatMax are the fiat limits to the cent: offers.fiat_*_exact,
	// or the truncated whole-unit fiat_* column for rows written before the
	// exact columns existed.
	FiatMin *float64 `json:"fiat_min"`
	FiatMax *float64 `json:"fiat_max"`
	// VolumeDenomination is the unit the maker fixed the volume in: "BTC", or
	// the fiat currency code. The other unit's min/max are only the conversion
	// at the current price. Empty for offers persisted before it was recorded.
	VolumeDenomination string `json:"volume_denomination,omitempty"`
	// PaymentMethods lists the payment methods accepted by this offer.
	PaymentMethods []string `json:"payment_methods"`
	// OfferID is the offer id value for the live offer.
	OfferID *string `json:"offer_id"`
	// FirstSeen is the first seen value for the live offer.
	FirstSeen string `json:"first_seen"`
	// LastSeen is the last seen value for the live offer.
	LastSeen string `json:"last_seen"`
	// PriceType is the price value used by the live offer.
	PriceType *string `json:"price_type"`
	// SecurityDepositPct is the real per-offer security deposit/bond fraction
	// (offers.security_deposit_pct), already picked for the taker's side at
	// snapshot time. Nil for exchanges with no deposit concept, or offers
	// snapshotted before this was persisted.
	SecurityDepositPct *float64 `json:"security_deposit_pct"`
	// CounterpartyStake* is the maker's lock (Bisq 1 maker deposit, RoboSats
	// bond). Nil when the venue has no lock, or the offer predates the column.
	CounterpartyStakeBTC *float64 `json:"counterparty_stake_btc"`
	CounterpartyStakePct *float64 `json:"counterparty_stake_pct"`
	// SellerRating* are the maker's normalized reputation (internal/sellerrating).
	// Score is 0-100, nil when no signal is obtainable; Confidence records the
	// methodology ('unavailable' when there is none); Raw holds the source inputs.
	SellerRatingScore      *float64        `json:"seller_rating_score"`
	SellerRatingConfidence *string         `json:"seller_rating_confidence"`
	SellerRatingRaw        json.RawMessage `json:"seller_rating_raw"`
	SellerRatingSignals    json.RawMessage `json:"seller_rating_signals"`
	// MakerID is the exchange's seller identity, used to look up per-maker data
	// the listing omits: Peach reputation and ratings, Hodl Hodl review history.
	MakerID string `json:"maker_id,omitempty"`
	// VenueNodePubKey scopes a Mostro order id to its coordinator. The source
	// event fields preserve the signed quote selected by execution.
	VenueNodePubKey      string     `json:"venue_node_pubkey,omitempty"`
	VenueNodeName        string     `json:"venue_node_name,omitempty"`
	VenueCoordinatorID   string     `json:"venue_coordinator_id,omitempty"`
	SourceEventID        string     `json:"source_event_id,omitempty"`
	SourceEventCreatedAt *time.Time `json:"source_event_created_at,omitempty"`
	ProtocolVersion      int        `json:"protocol_version,omitempty"`
}

// LifecyclePoint is a single price observation from the order_lifecycle table.
type LifecyclePoint struct {
	// Time records the relevant time for the lifecycle point.
	Time string `json:"time"`
	// Price is the price value used by the lifecycle point.
	Price float64 `json:"price"`
	// NetPremiumPct is a percentage value.
	NetPremiumPct *float64 `json:"net_premium_pct,omitempty"`
}

type liveOfferStatus struct {
	IsLive    bool   `json:"is_live"`
	FirstSeen string `json:"first_seen"`
	LastSeen  string `json:"last_seen"`
}

type liveOfferPricing struct {
	PriceType         string  `json:"price_type"`
	FiatCurrency      string  `json:"fiat_currency"`
	OfferPrice        float64 `json:"offer_price"`
	RefPrice          float64 `json:"ref_price"`
	RawPremiumPercent float64 `json:"raw_premium_percent"`
}

type liveOfferVolumeLimits struct {
	BTCMin  *float64 `json:"btc_min"`
	BTCMax  *float64 `json:"btc_max"`
	FiatMin *float64 `json:"fiat_min"`
	FiatMax *float64 `json:"fiat_max"`
	// VolumeDenomination names the fixed pair: "BTC" or the fiat code.
	VolumeDenomination string `json:"volume_denomination,omitempty"`
}

type liveOfferBTCNetworkFee struct {
	BTC                     float64                        `json:"btc"`
	Method                  string                         `json:"method"`
	Tier                    string                         `json:"tier"`
	Confidence              float64                        `json:"confidence"`
	NumTxs                  int                            `json:"num_txs"`
	RequiredConfirmations   int                            `json:"required_confirmations"`
	EstimatedArrivalMinutes int                            `json:"estimated_arrival_minutes"`
	Detail                  *tradecost.BTCNetworkFeeDetail `json:"detail,omitempty"`
}

type liveOfferRoute struct {
	CEX        string `json:"cex"`
	Settlement string `json:"settlement"`
}

// resolvedRoute is the executable route selected by Unified API. Consumers pass
// it to taker controller unchanged, avoiding a second route calculation there.
type resolvedRoute struct {
	ConfigVersion          int64           `json:"config_version"`
	SnapshotRevision       int64           `json:"snapshot_revision"`
	ResolvedAt             string          `json:"resolved_at"`
	TradeMode              string          `json:"trade_mode"`
	TargetDirection        string          `json:"target_direction"`
	MarketSide             string          `json:"market_side"`
	Provider               string          `json:"provider"`
	HedgeVenue             string          `json:"hedge_venue,omitempty"`
	HedgeSide              string          `json:"hedge_side,omitempty"`
	HedgeNotional          float64         `json:"hedge_notional_btc,omitempty"`
	Leverage               float64         `json:"leverage,omitempty"`
	Settlement             string          `json:"settlement"`
	NeedsHub               bool            `json:"needs_hub"`
	NeedsLightning         bool            `json:"needs_lightning"`
	FiatCurrency           string          `json:"fiat_currency"`
	FiatAmount             float64         `json:"fiat_amount"`
	BTCAmount              float64         `json:"btc_amount"`
	RequiredCapital        float64         `json:"required_capital"`
	RequiredBTCLiquidity   float64         `json:"required_btc_liquidity"`
	SecurityDepositBTC     float64         `json:"security_deposit_btc"`
	RoutingFeeAllowanceSat int64           `json:"routing_fee_allowance_sat"`
	CEXWithdrawalFeeBTC    float64         `json:"cex_withdrawal_fee_btc"`
	SwapSafetyHeadroomBTC  float64         `json:"swap_safety_headroom_btc"`
	TotalCostBTC           float64         `json:"total_cost_btc"`
	TotalCostPercent       float64         `json:"total_cost_percent"`
	NetPremiumPercent      float64         `json:"net_premium_percent"`
	CostInputs             routeCostInputs `json:"cost_inputs"`
}

type routeCostInputs struct {
	ReferencePrice         float64 `json:"reference_price"`
	FeeTier                string  `json:"fee_tier"`
	CoupledHedge           bool    `json:"coupled_hedge"`
	SpotTakerFeeBTC        float64 `json:"spot_taker_fee_btc"`
	WithdrawalFeeBTC       float64 `json:"withdrawal_fee_btc"`
	HedgeOpenFeeBTC        float64 `json:"hedge_open_fee_btc"`
	HedgeCloseFeeBTC       float64 `json:"hedge_close_fee_btc"`
	ProjectedFundingFeeBTC float64 `json:"projected_funding_fee_btc"`
	FundingCostAvailable   bool    `json:"funding_cost_available"`
	DEXFeeBTC              float64 `json:"dex_fee_btc"`
	MinerFeeBTC            float64 `json:"miner_fee_btc"`
	ConversionFeeBTC       float64 `json:"conversion_fee_btc"`
}

type routeResolution struct {
	Status string `json:"status"`
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type liveOfferMetadata struct {
	RouteResolution routeResolution `json:"route_resolution"`
	ResolvedRoute   *resolvedRoute  `json:"resolved_route,omitempty"`
}

// transactionalRoutingSettings is the routing-relevant projection of the
// singleton settings row. It is cached in the hub so a websocket fan-out uses
// one coherent policy snapshot for every offer in the payload.
type transactionalRoutingSettings struct {
	FiatCurrency     string
	AmountSource     string
	AmountFiat       *float64
	TradeMode        string
	TargetDirection  string
	FeeTier          string
	CoupledHedge     bool
	ConfigVersion    int64
	SnapshotRevision int64
	ResolvedAt       string
}

type liveOfferPremium struct {
	TradeCostPercent float64 `json:"trade_cost_percent"`
	NetPercent       float64 `json:"net_percent"`
}

type liveOfferProfit struct {
	BTC  float64 `json:"btc"`
	Fiat float64 `json:"fiat"`
}

type liveOfferCostComponent struct {
	Pct float64 `json:"pct"`
	BTC float64 `json:"btc"`
}

type liveOfferNetworkCost struct {
	Pct float64 `json:"pct"`
	BTC float64 `json:"btc"`
}

type liveOfferScenarioCosts struct {
	CexTaker   liveOfferCostComponent        `json:"cex_taker"`
	Withdrawal liveOfferCostComponent        `json:"withdrawal"`
	DexFee     liveOfferCostComponent        `json:"dex_fee"`
	Network    liveOfferNetworkCost          `json:"network"`
	Conversion tradecost.ConversionBreakdown `json:"conversion"`
	Hedge      tradecost.HedgeBreakdown      `json:"hedge"`
	Total      liveOfferCostComponent        `json:"total"`
}

// liveOfferModeVariant is the economics for an alternate trade mode on the
// same spot route (currently Hedgeless Double Collateral).
type liveOfferModeVariant struct {
	Route            liveOfferRoute               `json:"route"`
	NumNetworkTxs    int                          `json:"num_network_txs"`
	NetworkFeeMethod string                       `json:"network_fee_method"`
	Premium          liveOfferPremium             `json:"premium"`
	Profit           liveOfferProfit              `json:"profit"`
	Costs            liveOfferScenarioCosts       `json:"costs"`
	AbortCost        tradecost.AbortCostBreakdown `json:"abort_cost"`
	Capital          tradecost.CapitalRequirement `json:"capital"`
}

type liveOfferScenario struct {
	CapFiat                   *float64                     `json:"cap_fiat,omitempty"`
	TradeSizeBTC              float64                      `json:"trade_size_btc"`
	TradeSizeFiat             float64                      `json:"trade_size_fiat"`
	Route                     liveOfferRoute               `json:"route"`
	Premium                   liveOfferPremium             `json:"premium"`
	Profit                    liveOfferProfit              `json:"profit"`
	Costs                     liveOfferScenarioCosts       `json:"costs"`
	AbortCost                 tradecost.AbortCostBreakdown `json:"abort_cost"`
	Capital                   tradecost.CapitalRequirement `json:"capital"` // hedgefull single-collateral capital
	ManualRouteOptions        tradecost.ManualRouteOptions `json:"manual_route_options"`
	HedgelessDoubleCollateral *liveOfferModeVariant        `json:"hedgeless_double_collateral,omitempty"`
}

type liveOfferAnalysis struct {
	FullVolume   liveOfferScenario  `json:"full_volume"`
	CappedVolume *liveOfferScenario `json:"capped_volume,omitempty"`
	// CappedVolumeExecutable is false when the offer's minimum amount is above
	// the max fiat limit, so no trade within the cap exists. Omitted when no
	// limit is configured.
	CappedVolumeExecutable *bool              `json:"capped_volume_executable,omitempty"`
	MinVolume              *liveOfferScenario `json:"min_volume,omitempty"`
}

type liveOfferAPI struct {
	VenueNodePubKey      string     `json:"venue_node_pubkey,omitempty"`
	VenueNodeName        string     `json:"venue_node_name,omitempty"`
	VenueCoordinatorID   string     `json:"venue_coordinator_id,omitempty"`
	SourceEventID        string     `json:"source_event_id,omitempty"`
	SourceEventCreatedAt *time.Time `json:"source_event_created_at,omitempty"`
	ProtocolVersion      int        `json:"protocol_version,omitempty"`

	ID                     int64                  `json:"id"`
	Exchange               string                 `json:"exchange"`
	OfferID                string                 `json:"offer_id"`
	PaymentMethods         []string               `json:"payment_methods"`
	Direction              string                 `json:"direction"`
	Status                 liveOfferStatus        `json:"status"`
	Pricing                liveOfferPricing       `json:"pricing"`
	VolumeLimits           liveOfferVolumeLimits  `json:"volume_limits"`
	BTCNetworkFee          liveOfferBTCNetworkFee `json:"btc_network_fee"`
	Analysis               liveOfferAnalysis      `json:"analysis"`
	Metadata               liveOfferMetadata      `json:"metadata"`
	SellerRatingScore      *float64               `json:"seller_rating_score"`
	SellerRatingConfidence *string                `json:"seller_rating_confidence"`
	SellerRatingRaw        json.RawMessage        `json:"seller_rating_raw,omitempty"`
	SellerRatingSignals    json.RawMessage        `json:"seller_rating_signals,omitempty"`
	CounterpartyStakeBTC   *float64               `json:"counterparty_stake_btc"`
	CounterpartyStakePct   *float64               `json:"counterparty_stake_pct"`
}

// liveOutOffer is the shape sent to clients — includes computed premium fields.
type liveOutOffer struct {
	VenueNodePubKey      string     `json:"venue_node_pubkey,omitempty"`
	VenueNodeName        string     `json:"venue_node_name,omitempty"`
	VenueCoordinatorID   string     `json:"venue_coordinator_id,omitempty"`
	SourceEventID        string     `json:"source_event_id,omitempty"`
	SourceEventCreatedAt *time.Time `json:"source_event_created_at,omitempty"`
	ProtocolVersion      int        `json:"protocol_version,omitempty"`

	ID                        int64                         `json:"id"`
	Exchange                  string                        `json:"exchange"`
	FiatCurrency              string                        `json:"fiat_currency"`
	Direction                 string                        `json:"direction"`
	Price                     float64                       `json:"price"`
	RawPremiumPct             float64                       `json:"raw_premium_percent"` // explicit alias for PriceDiffPct
	PriceDiffPct              float64                       `json:"price_diff_percent"`
	RefPrice                  float64                       `json:"ref_price"`
	TradeCostPct              float64                       `json:"trade_cost_percent"`                // estimated CEX→DEX arbitrage cost as % of trade value
	NetPremiumPct             float64                       `json:"net_premium_percent"`               // PriceDiffPct minus TradeCostPct
	EstimatedProfitBTC        float64                       `json:"estimated_profit_btc"`              // estimated BTC profit for the offer's full trade size
	EstimatedProfitFiat       float64                       `json:"estimated_profit_fiat"`             // estimated fiat profit for the offer's full trade size
	CostBreakdown             tradecost.CostBreakdown       `json:"cost_breakdown"`                    // per-component cost detail (full size)
	CostBreakdownCapped       *tradecost.CostBreakdown      `json:"cost_breakdown_capped,omitempty"`   // capped to max fiat limit (only set when limit < offer size)
	CappedTradeExecutable     *bool                         `json:"capped_trade_executable,omitempty"` // false when the offer's minimum exceeds the max fiat limit; nil without a limit
	AbortCost                 tradecost.AbortCostBreakdown  `json:"abort_cost"`
	AbortCostCapped           *tradecost.AbortCostBreakdown `json:"abort_cost_capped,omitempty"`
	TradeCostPctCapped        *float64                      `json:"trade_cost_percent_capped,omitempty"`
	NetPremiumPctCapped       *float64                      `json:"net_premium_percent_capped,omitempty"`
	EstimatedProfitBTCCapped  *float64                      `json:"estimated_profit_btc_capped,omitempty"`  // estimated BTC profit at the max fiat cap
	EstimatedProfitFiatCapped *float64                      `json:"estimated_profit_fiat_capped,omitempty"` // estimated fiat profit at the max fiat cap
	CostBreakdownMin          *tradecost.CostBreakdown      `json:"cost_breakdown_min,omitempty"`           // at the offer's min amount (only set when min < full size)
	HedgelessOnlyBreakdown    *tradecost.CostBreakdown      `json:"-"`                                      // spot-only route when hedgefull cannot be priced
	HedgelessOnlyCapped       *tradecost.CostBreakdown      `json:"-"`
	HedgelessOnlyMin          *tradecost.CostBreakdown      `json:"-"`
	ManualRouteOptions        tradecost.ManualRouteOptions  `json:"-"`
	ManualRouteOptionsCapped  *tradecost.ManualRouteOptions `json:"-"`
	ManualRouteOptionsMin     *tradecost.ManualRouteOptions `json:"-"`
	TradeCostPctMin           *float64                      `json:"trade_cost_percent_min,omitempty"`
	NetPremiumPctMin          *float64                      `json:"net_premium_percent_min,omitempty"`
	BTCMin                    *float64                      `json:"btc_min"`
	BTCMax                    *float64                      `json:"btc_max"`
	FiatMin                   *float64                      `json:"fiat_min"`
	FiatMax                   *float64                      `json:"fiat_max"`
	VolumeDenomination        string                        `json:"volume_denomination,omitempty"`
	PaymentMethods            []string                      `json:"payment_methods"`
	OfferID                   *string                       `json:"offer_id"`
	FirstSeen                 string                        `json:"first_seen"`
	LastSeen                  string                        `json:"last_seen"`
	IsLive                    bool                          `json:"is_live"`
	PriceType                 *string                       `json:"price_type"`
	SellerRatingScore         *float64                      `json:"seller_rating_score"`
	SellerRatingConfidence    *string                       `json:"seller_rating_confidence"`
	SellerRatingRaw           json.RawMessage               `json:"seller_rating_raw,omitempty"`
	SellerRatingSignals       json.RawMessage               `json:"seller_rating_signals,omitempty"`
	CounterpartyStakeBTC      *float64                      `json:"counterparty_stake_btc"`
	CounterpartyStakePct      *float64                      `json:"counterparty_stake_pct"`
	Lifecycle                 []LifecyclePoint              `json:"lifecycle,omitempty"`
	ResolvedRoute             *resolvedRoute                `json:"-"`
	RouteResolution           routeResolution               `json:"-"`
	// capInputs is what pricing a trade at a viewer's max position size needs.
	// The capped fields above are filled per subscription by withPositionCap,
	// never by the shared book build.
	capInputs liveCapInputs
}

// liveCapInputs carries an offer's pricing inputs from the book build so the
// capped scenario can be computed for each viewer's own cap.
type liveCapInputs struct {
	offer              LiveOffer
	premiumPct         float64
	btcSize            float64
	refPrice           float64
	excludedSpotCEXes  []string
	excludedHedgeCEXes []string
	feeTier            string
	coupledHedge       bool
}

func normalizePriceType(priceType *string) string {
	if priceType == nil {
		return "unknown"
	}
	switch strings.ToLower(strings.TrimSpace(*priceType)) {
	case "fixed":
		return "fixed"
	case "floating":
		return "floating"
	default:
		return "unknown"
	}
}

func derefStringOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func routingSettlement(bd tradecost.CostBreakdown) string {
	if strings.TrimSpace(bd.RoutingProfile) != "" {
		return bd.RoutingProfile
	}
	return bd.RouteMethod
}

func scenarioCostsFromBreakdown(bd tradecost.CostBreakdown) liveOfferScenarioCosts {
	return liveOfferScenarioCosts{
		CexTaker: liveOfferCostComponent{
			Pct: bd.CexTakerFeePct,
			BTC: bd.CexTakerFeeBTC,
		},
		Withdrawal: liveOfferCostComponent{
			Pct: bd.WithdrawalFeePct,
			BTC: bd.WithdrawalFeeBTC,
		},
		DexFee: liveOfferCostComponent{
			Pct: bd.DexFeePct,
			BTC: bd.DexFeeBTC,
		},
		Network: liveOfferNetworkCost{
			Pct: bd.NetworkFeePct,
			BTC: bd.NetworkFeeBTC,
		},
		Conversion: bd.Conversion,
		Hedge:      bd.Hedge,
		Total: liveOfferCostComponent{
			Pct: bd.TotalCostPct,
			BTC: bd.TotalCostBTC,
		},
	}
}

func buildModeVariantFromBreakdown(bd tradecost.CostBreakdown, refPrice float64) liveOfferModeVariant {
	return liveOfferModeVariant{
		Route:            liveOfferRoute{CEX: bd.RouteCEX, Settlement: routingSettlement(bd)},
		NumNetworkTxs:    bd.NumNetworkTxs,
		NetworkFeeMethod: bd.NetworkFeeMethod,
		Premium: liveOfferPremium{
			TradeCostPercent: bd.TotalCostPct,
			NetPercent:       bd.EstimatedProfitPct,
		},
		Profit: liveOfferProfit{
			BTC:  bd.EstimatedProfitBTC,
			Fiat: tradecost.Round2(bd.EstimatedProfitBTC * refPrice),
		},
		Costs:     scenarioCostsFromBreakdown(bd),
		AbortCost: tradecost.AbortCostFromBreakdown(bd),
		Capital:   bd.Capital,
	}
}

func buildScenarioFromBreakdown(bd tradecost.CostBreakdown, refPrice float64, capFiat *float64, tradeCostPct float64, netPremiumPct float64, manualOptions tradecost.ManualRouteOptions) liveOfferScenario {
	scenario := liveOfferScenario{
		CapFiat:       capFiat,
		TradeSizeBTC:  bd.BTCAmount,
		TradeSizeFiat: tradecost.Round2(bd.BTCAmount * refPrice),
		Route: liveOfferRoute{
			CEX:        bd.RouteCEX,
			Settlement: routingSettlement(bd),
		},
		Premium: liveOfferPremium{
			TradeCostPercent: tradeCostPct,
			NetPercent:       netPremiumPct,
		},
		Profit: liveOfferProfit{
			BTC:  bd.EstimatedProfitBTC,
			Fiat: tradecost.Round2(bd.EstimatedProfitBTC * refPrice),
		},
		Costs:              scenarioCostsFromBreakdown(bd),
		AbortCost:          tradecost.AbortCostFromBreakdown(bd),
		Capital:            bd.Capital,
		ManualRouteOptions: manualOptions,
	}
	if bd.TradeDirection == "bid" {
		if hedgeless := tradecost.DeriveHedgelessDoubleCollateral(bd); hedgeless.RouteCEX != "" {
			variant := buildModeVariantFromBreakdown(hedgeless, refPrice)
			scenario.HedgelessDoubleCollateral = &variant
		}
	}
	return scenario
}

func buildBTCLiveNetworkFee(bd tradecost.CostBreakdown, requiredConfirmations int) liveOfferBTCNetworkFee {
	etaMinutes := 0
	if bd.NetworkFeeDetail != nil {
		etaMinutes = bd.NetworkFeeDetail.SelectedFullConfirmationMinutes
		if bd.NetworkFeeDetail.RequiredConfirmations > 0 {
			requiredConfirmations = bd.NetworkFeeDetail.RequiredConfirmations
		}
	}
	return liveOfferBTCNetworkFee{
		BTC:                     bd.NetworkFeeBTC,
		Method:                  bd.NetworkFeeMethod,
		Tier:                    bd.NetworkFeeTier,
		Confidence:              bd.NetworkFeeConfidence,
		NumTxs:                  bd.NumNetworkTxs,
		RequiredConfirmations:   requiredConfirmations,
		EstimatedArrivalMinutes: etaMinutes,
		Detail:                  bd.NetworkFeeDetail,
	}
}

func buildLiveOfferAPI(o liveOutOffer, sub liveSubscription) liveOfferAPI {
	requiredConfirmations := tradecost.ResolveRequiredConfirmations(o.Direction, 0)
	api := liveOfferAPI{
		VenueNodePubKey: o.VenueNodePubKey, VenueNodeName: o.VenueNodeName, VenueCoordinatorID: o.VenueCoordinatorID, SourceEventID: o.SourceEventID, SourceEventCreatedAt: o.SourceEventCreatedAt, ProtocolVersion: o.ProtocolVersion,
		ID:             o.ID,
		Exchange:       o.Exchange,
		OfferID:        derefStringOrEmpty(o.OfferID),
		PaymentMethods: o.PaymentMethods,
		Direction:      o.Direction,
		Status: liveOfferStatus{
			IsLive:    o.IsLive,
			FirstSeen: o.FirstSeen,
			LastSeen:  o.LastSeen,
		},
		Pricing: liveOfferPricing{
			PriceType:         normalizePriceType(o.PriceType),
			FiatCurrency:      o.FiatCurrency,
			OfferPrice:        o.Price,
			RefPrice:          o.RefPrice,
			RawPremiumPercent: o.RawPremiumPct,
		},
		VolumeLimits: liveOfferVolumeLimits{
			BTCMin:             o.BTCMin,
			BTCMax:             o.BTCMax,
			FiatMin:            o.FiatMin,
			FiatMax:            o.FiatMax,
			VolumeDenomination: o.VolumeDenomination,
		},
		BTCNetworkFee: buildBTCLiveNetworkFee(o.CostBreakdown, requiredConfirmations),
		Analysis: liveOfferAnalysis{
			FullVolume:             buildScenarioFromBreakdown(o.CostBreakdown, o.RefPrice, nil, o.TradeCostPct, o.NetPremiumPct, o.ManualRouteOptions),
			CappedVolumeExecutable: o.CappedTradeExecutable,
		},
		Metadata:               liveOfferMetadata{RouteResolution: o.RouteResolution, ResolvedRoute: o.ResolvedRoute},
		SellerRatingScore:      o.SellerRatingScore,
		SellerRatingConfidence: o.SellerRatingConfidence,
		SellerRatingRaw:        o.SellerRatingRaw,
		SellerRatingSignals:    o.SellerRatingSignals,
		CounterpartyStakeBTC:   o.CounterpartyStakeBTC,
		CounterpartyStakePct:   o.CounterpartyStakePct,
	}
	attachHedgelessOnly(&api.Analysis.FullVolume, o.HedgelessOnlyBreakdown, o.RefPrice)
	if api.BTCNetworkFee.Method == "" && o.HedgelessOnlyBreakdown != nil {
		api.BTCNetworkFee = buildBTCLiveNetworkFee(*o.HedgelessOnlyBreakdown, requiredConfirmations)
	}
	if o.CostBreakdownCapped != nil && o.TradeCostPctCapped != nil && o.NetPremiumPctCapped != nil {
		capFiat := tradecost.Round2(o.CostBreakdownCapped.BTCAmount * o.RefPrice)
		manualOptions := tradecost.ManualRouteOptions{}
		if o.ManualRouteOptionsCapped != nil {
			manualOptions = *o.ManualRouteOptionsCapped
		}
		api.Analysis.CappedVolume = ptrScenario(buildScenarioFromBreakdown(*o.CostBreakdownCapped, o.RefPrice, &capFiat, *o.TradeCostPctCapped, *o.NetPremiumPctCapped, manualOptions))
		attachHedgelessOnly(api.Analysis.CappedVolume, o.HedgelessOnlyCapped, o.RefPrice)
	}
	if o.CostBreakdownMin != nil && o.TradeCostPctMin != nil && o.NetPremiumPctMin != nil {
		manualOptions := tradecost.ManualRouteOptions{}
		if o.ManualRouteOptionsMin != nil {
			manualOptions = *o.ManualRouteOptionsMin
		}
		api.Analysis.MinVolume = ptrScenario(buildScenarioFromBreakdown(*o.CostBreakdownMin, o.RefPrice, nil, *o.TradeCostPctMin, *o.NetPremiumPctMin, manualOptions))
		attachHedgelessOnly(api.Analysis.MinVolume, o.HedgelessOnlyMin, o.RefPrice)
	}
	return api
}

func ptrScenario(s liveOfferScenario) *liveOfferScenario {
	return &s
}

func computeDirectionalPremiumPct(direction string, offerPrice, refPrice float64) float64 {
	return lifecycle.DirectionalPremiumPct(direction, offerPrice, refPrice)
}

func selectBTCTradeSize(btcMax, btcMin *float64) float64 {
	if btcMax != nil && *btcMax > 0 {
		return *btcMax
	}
	if btcMin != nil && *btcMin > 0 {
		return *btcMin
	}
	return tradecost.DefaultBTCTradeSize()
}

// cappedTradeIsExecutable reports whether a trade within the max fiat limit
// reaches the offer's minimum amount. Only the side the maker fixed is
// compared: the other side is a price conversion that drifts with the market.
// Offers with no recorded denomination check both sides.
func cappedTradeIsExecutable(o LiveOffer, btcCap, fiatCap float64) bool {
	if btcCap <= 0 {
		return false
	}
	denomination := strings.ToUpper(strings.TrimSpace(o.VolumeDenomination))
	checkBTC := denomination == "" || denomination == "BTC"
	checkFiat := denomination != "BTC"
	if checkBTC && o.BTCMin != nil && *o.BTCMin > btcCap+1e-12 {
		return false
	}
	if checkFiat && o.FiatMin != nil && *o.FiatMin > fiatCap {
		return false
	}
	return true
}

func routeSizeForSettings(o LiveOffer, refPrice float64, settings transactionalRoutingSettings) (float64, bool) {
	btcSize := selectBTCTradeSize(o.BTCMax, o.BTCMin)
	amount := settings.AmountFiat
	if btcSize <= 0 || amount == nil || *amount <= 0 || refPrice <= 0 {
		return 0, false
	}
	btcSize = math.Min(btcSize, *amount/refPrice)
	if o.BTCMin != nil && btcSize+1e-12 < *o.BTCMin {
		return 0, false
	}
	return btcSize, true
}

func resolvedRouteFromBreakdown(bd tradecost.CostBreakdown, fiatCurrency string, settings transactionalRoutingSettings) *resolvedRoute {
	if bd.RouteCEX == "" || bd.BTCAmount <= 0 {
		return nil
	}
	requiredBTCLiquidity := bd.Capital.BTCLiquidityBTC
	if bd.RouteMethod == "onchain_swap" {
		// Hedgefull capital does not populate BTCLiquidityBTC because it is not
		// backed by the pre-funded LND pool. Swap execution still needs the full
		// Lightning payment amount: the DEX position plus its security deposit.
		requiredBTCLiquidity = tradecost.Round8(bd.BTCAmount + bd.Capital.SecurityDepositBTC)
	}
	requiredCapital := bd.Capital.TotalFiat
	if settings.TradeMode == tradecost.TradeModeHedgelessDoubleCollateral && bd.Capital.FiatCollateral > 0 {
		// In hedgeless mode the pre-funded BTC pool is checked separately against LND;
		// the CEX fiat balance only needs to cover the replacement spot purchase.
		requiredCapital = bd.Capital.FiatCollateral
	}
	route := &resolvedRoute{
		ConfigVersion: settings.ConfigVersion, SnapshotRevision: settings.SnapshotRevision, ResolvedAt: settings.ResolvedAt, TradeMode: settings.TradeMode,
		TargetDirection: settings.TargetDirection, MarketSide: bd.TradeDirection,
		Provider: bd.RouteCEX, Settlement: bd.RouteMethod,
		FiatCurrency: fiatCurrency, BTCAmount: bd.BTCAmount,
		FiatAmount:           tradecost.Round2(bd.BTCAmount * bd.Capital.BTCPrice),
		RequiredCapital:      requiredCapital,
		RequiredBTCLiquidity: requiredBTCLiquidity,
		SecurityDepositBTC:   bd.Capital.SecurityDepositBTC,
		TotalCostBTC:         bd.TotalCostBTC, TotalCostPercent: bd.TotalCostPct,
		NetPremiumPercent: bd.EstimatedProfitPct,
		CostInputs: routeCostInputs{
			ReferencePrice: bd.Capital.BTCPrice, FeeTier: settings.FeeTier, CoupledHedge: settings.CoupledHedge,
			SpotTakerFeeBTC: bd.CexTakerFeeBTC, WithdrawalFeeBTC: bd.WithdrawalFeeBTC,
			HedgeOpenFeeBTC: bd.Hedge.OpenFeeBTC, HedgeCloseFeeBTC: bd.Hedge.CloseFeeBTC,
			ProjectedFundingFeeBTC: 0, FundingCostAvailable: false,
			DEXFeeBTC: bd.DexFeeBTC, MinerFeeBTC: bd.NetworkFeeBTC, ConversionFeeBTC: bd.Conversion.FeeSumBTC,
		},
	}
	route.NeedsHub = route.Settlement == "onchain_hub" || route.Settlement == "onchain_swap"
	route.NeedsLightning = route.Settlement == "onchain_swap"
	if route.NeedsLightning {
		route.RoutingFeeAllowanceSat = int64(math.Ceil(bd.Conversion.RoutingFeeBTC * 1e8))
		if route.RoutingFeeAllowanceSat <= 0 {
			route.RoutingFeeAllowanceSat = 100
		}
		route.CEXWithdrawalFeeBTC = bd.WithdrawalFeeBTC
		route.SwapSafetyHeadroomBTC = 0.00001
	}
	if settings.TradeMode == tradecost.TradeModeHedgefullSingleCollateral {
		route.HedgeVenue = bd.Hedge.Venue
		route.HedgeSide = bd.Hedge.Side
		route.HedgeNotional = bd.BTCAmount
		if bd.Hedge.Position != nil {
			route.HedgeNotional = bd.BTCAmount * bd.Hedge.Position.HedgeRatio
			route.Leverage = bd.Hedge.Position.LeverageUsed
		}
	}
	return route
}

func marketSideForOffer(direction string) string {
	if strings.EqualFold(strings.TrimSpace(direction), "sell") || strings.EqualFold(strings.TrimSpace(direction), "ask") {
		return "ask"
	}
	return "bid"
}

func blockedRoute(code, reason string) routeResolution {
	return routeResolution{Status: "blocked", Code: code, Reason: reason}
}

func outOfScopeRoute(code, reason string) routeResolution {
	return routeResolution{Status: "out_of_scope", Code: code, Reason: reason}
}

func computeNetPremiumFieldsFull(premiumPct float64, btcSize float64, refPriceEUR float64, dexExchange string, direction string, _ int, excludedSpotCEXes, excludedHedgeCEXes []string, feeTier string, coupledHedge bool, realDepositPct *float64) (float64, float64, tradecost.CostBreakdown) {
	// Always preserve the offer's executable trade size on the breakdown, even when
	// we skip cost routing (non-positive premium / no optimizer / no route). Otherwise
	// analysis.full_volume.trade_size_* becomes 0 and the live Size column shows 0€
	// despite volume_limits still carrying a real btc_max/fiat_max.
	emptySize := tradecost.CostBreakdown{BTCAmount: btcSize}
	if tradeRouteOptimizer == nil || premiumPct <= 0 {
		return 0, 0, emptySize
	}

	bd := tradeRouteOptimizer.BestBreakdownFullWithExclusions(btcSize, refPriceEUR, dexExchange, direction, 0, excludedSpotCEXes, excludedHedgeCEXes, feeTier, coupledHedge, realDepositPct)
	if bd.RouteCEX == "" {
		return 0, 0, emptySize
	}
	netPremium := math.Round((premiumPct-bd.TotalCostPct)*100) / 100
	bd.EstimatedProfitPct = netPremium
	bd.EstimatedProfitBTC = math.Round((bd.BTCAmount*(netPremium/100))*1e8) / 1e8
	return bd.TotalCostPct, netPremium, bd
}

// computeHedgelessOnlyBreakdown prices a spot-only route when hedgefull routing
// cannot find any hedge venue. Bid offers are converted to hedgeless double-
// collateral economics; ask offers keep the spot-only cost shape.
func computeHedgelessOnlyBreakdown(premiumPct float64, btcSize float64, refPriceEUR float64, dexExchange string, direction string, _ int, excludedSpotCEXes, excludedHedgeCEXes []string, feeTier string, coupledHedge bool, realDepositPct *float64) *tradecost.CostBreakdown {
	if tradeRouteOptimizer == nil || premiumPct <= 0 || btcSize <= 0 {
		return nil
	}
	spot := tradeRouteOptimizer.BestBreakdownSpotOnlyWithExclusions(btcSize, refPriceEUR, dexExchange, direction, 0, excludedSpotCEXes, excludedHedgeCEXes, feeTier, coupledHedge, realDepositPct)
	if spot.RouteCEX == "" {
		return nil
	}
	bd := spot
	if spot.TradeDirection == "bid" {
		if hedgeless := tradecost.DeriveHedgelessDoubleCollateral(spot); hedgeless.RouteCEX != "" {
			bd = hedgeless
		}
	}
	netPremium := math.Round((premiumPct-bd.TotalCostPct)*100) / 100
	bd.EstimatedProfitPct = netPremium
	bd.EstimatedProfitBTC = math.Round((bd.BTCAmount*(netPremium/100))*1e8) / 1e8
	return &bd
}

func attachHedgelessOnly(scenario *liveOfferScenario, hedgelessOnly *tradecost.CostBreakdown, refPrice float64) {
	if scenario == nil || hedgelessOnly == nil || hedgelessOnly.RouteCEX == "" {
		return
	}
	if scenario.HedgelessDoubleCollateral != nil {
		return
	}
	variant := buildModeVariantFromBreakdown(*hedgelessOnly, refPrice)
	scenario.HedgelessDoubleCollateral = &variant
	// Keep size metadata usable even when the hedgefull parent route is empty.
	if scenario.TradeSizeBTC <= 0 {
		scenario.TradeSizeBTC = hedgelessOnly.BTCAmount
		scenario.TradeSizeFiat = tradecost.Round2(hedgelessOnly.BTCAmount * refPrice)
	}
}

func computeManualRouteOptions(btcSize float64, refPriceEUR float64, dexExchange string, direction string, _ int, excludedSpotCEXes, excludedHedgeCEXes []string, feeTier string) tradecost.ManualRouteOptions {
	if tradeRouteOptimizer == nil || btcSize <= 0 {
		return tradecost.ManualRouteOptions{}
	}
	return tradeRouteOptimizer.ManualRouteOptionsForTradeWithExclusions(btcSize, refPriceEUR, dexExchange, direction, 0, excludedSpotCEXes, excludedHedgeCEXes, feeTier)
}

// LiveHub keeps raw snapshot offers separate from the immutable enriched route
// book served to REST and WebSocket clients.
type LiveHub struct {
	offersMu  sync.RWMutex
	offers    []LiveOffer
	lifecycle map[int64][]LifecyclePoint // keyed by offer DB ID; protected by offersMu
	bookMu    sync.RWMutex
	book      []liveOutOffer
	bookReady bool
	revision  int64
	// bookRevision is the revision h.book was built for.
	bookRevision int64
	rebuildMu    sync.Mutex

	// cappedBooks caches each (fiat, cap) view of the book for bookRevision
	// of cappedRevision, so viewers sharing a cap share the computation.
	cappedMu       sync.Mutex
	cappedRevision int64
	cappedBooks    map[liveCapKey][]liveOutOffer

	subsMu      sync.Mutex
	subscribers map[chan []byte]liveSubscription
	// payloads caches each subscription's serialized book for
	// payloadRevision; stalePayloads keeps the previous revision's bytes as
	// the marshal-failure fallback. Both are bounded by maxCachedPayloads.
	payloadMu       sync.Mutex
	payloadRevision int64
	payloads        map[liveSubscription]*livePayload
	stalePayloads   map[liveSubscription][]byte

	capabilitiesMu     sync.RWMutex
	excludedSpotCEXes  string
	excludedHedgeCEXes string
	spotBlockCode      string
	hedgeBlockCode     string
	routingSettingsMu  sync.RWMutex
	routingSettings    transactionalRoutingSettings
}

var liveRefreshMu sync.Mutex

type liveSubscription struct {
	cex  string
	fiat string
	// capFiat is the viewer's max position size in fiat. It only shapes the
	// displayed capped scenario; routes come from the server's settings.
	capFiat float64
}

var hub = &LiveHub{
	lifecycle:   make(map[int64][]LifecyclePoint),
	subscribers: make(map[chan []byte]liveSubscription),
}

// setOffers replaces the in-memory offer list and broadcasts to all subscribers.
func (h *LiveHub) setOffers(offers []LiveOffer) {
	h.offersMu.Lock()
	h.offers = append([]LiveOffer(nil), offers...)
	h.offersMu.Unlock()
	appMetrics.setOffersInHub(len(offers))
	h.rebuildRouteBook()
	h.broadcastAll()
}

// rebuildRouteBook resolves every route against one immutable backend context,
// then swaps the complete book in a single write. Request and websocket paths
// only filter/serialize this cached result.
func (h *LiveHub) rebuildRouteBook() {
	h.rebuildMu.Lock()
	defer h.rebuildMu.Unlock()
	h.routingSettingsMu.RLock()
	settings := h.routingSettings
	h.routingSettingsMu.RUnlock()
	if settings.FeeTier == "" {
		settings.FeeTier = "economic"
	}
	h.bookMu.Lock()
	h.revision++
	revision := h.revision
	h.bookMu.Unlock()
	settings.SnapshotRevision = revision
	settings.ResolvedAt = time.Now().UTC().Format(time.RFC3339Nano)
	book := h.buildOutOffers(settings)
	h.bookMu.Lock()
	h.book = book
	h.bookReady = true
	h.bookRevision = revision
	h.bookMu.Unlock()
	if appMetrics != nil {
		for _, offer := range book {
			appMetrics.observeRouteResolution(offer.RouteResolution.Status, offer.RouteResolution.Code)
		}
	}
	counts := make(map[string]int)
	for _, offer := range book {
		key := offer.RouteResolution.Status
		if offer.RouteResolution.Code != "" {
			key += ":" + offer.RouteResolution.Code
		}
		counts[key]++
	}
	slog.Info("snapshot route book rebuilt", "revision", revision, "offers", len(book), "route_counts", counts)
}

// refreshLiveHub atomically replaces the cached book only after PostgreSQL has
// returned a complete result. A failed refresh deliberately leaves the previous
// book visible.
func refreshLiveHub(ctx context.Context, pushed []LiveOffer) error {
	if db == nil {
		return nil
	}
	liveRefreshMu.Lock()
	defer liveRefreshMu.Unlock()

	offers, err := newLiveOfferRepository(db).Load(ctx)
	if err != nil {
		return err
	}
	if len(pushed) > 0 {
		makers := make(map[int64]string, len(pushed))
		for _, offer := range pushed {
			if offer.MakerID != "" {
				makers[offer.ID] = offer.MakerID
			}
		}
		for i := range offers {
			offers[i].MakerID = makers[offers[i].ID]
		}
	}
	hub.setOffers(offers)
	return nil
}

func (h *LiveHub) getOffers() []LiveOffer {
	h.offersMu.RLock()
	defer h.offersMu.RUnlock()
	cp := make([]LiveOffer, len(h.offers))
	copy(cp, h.offers)
	return cp
}

// rawPremiumLiveCountsByFiat counts currently live offers whose directional
// raw premium is positive, grouped by enabled fiat currency.
func (h *LiveHub) rawPremiumLiveCountsByFiat() map[string]int {
	counts := make(map[string]int, len(fiat.Enabled))
	for _, currency := range fiat.Enabled {
		counts[currency] = 0
	}
	if h == nil {
		return counts
	}
	for _, offer := range h.getOffers() {
		refPrice := offer.ReferencePrice
		if refPrice <= 0 {
			refPrice = getCexPrice(defaultCEX)
		}
		if computeDirectionalPremiumPct(offer.Direction, offer.Price, refPrice) <= 0 {
			continue
		}
		currency, ok := fiat.Normalize(offer.FiatCurrency)
		if !ok {
			continue
		}
		counts[currency]++
	}
	return counts
}

// setCapabilityExclusions updates the server-authoritative routing overlay.
// Keeping it separate from subscription preferences means policy and credential
// changes also affect clients that already have a WebSocket connection open.
func (h *LiveHub) setCapabilityExclusions(spot, hedge []string) {
	spotJoined := strings.Join(spot, ",")
	hedgeJoined := strings.Join(hedge, ",")
	h.capabilitiesMu.Lock()
	changed := h.excludedSpotCEXes != spotJoined || h.excludedHedgeCEXes != hedgeJoined || h.spotBlockCode != "" || h.hedgeBlockCode != ""
	h.excludedSpotCEXes = spotJoined
	h.excludedHedgeCEXes = hedgeJoined
	h.spotBlockCode = ""
	h.hedgeBlockCode = ""
	h.capabilitiesMu.Unlock()
	if changed {
		h.rebuildRouteBook()
		h.broadcastAll()
	}
}

func (h *LiveHub) capabilityExclusions() (spot, hedge []string) {
	h.capabilitiesMu.RLock()
	defer h.capabilitiesMu.RUnlock()
	return parseExcludedCEXes(h.excludedSpotCEXes), parseExcludedCEXes(h.excludedHedgeCEXes)
}

func (h *LiveHub) setTransactionalRoutingSettings(settings transactionalRoutingSettings) {
	h.routingSettingsMu.Lock()
	changed := !routingSettingsEqual(h.routingSettings, settings)
	h.routingSettings = settings
	h.routingSettingsMu.Unlock()
	if changed {
		h.rebuildRouteBook()
		h.broadcastAll()
	}
}

func (h *LiveHub) setSnapshotRoutingContext(settings transactionalRoutingSettings, spot, hedge []string, spotBlockCode, hedgeBlockCode string) {
	spotJoined := strings.Join(spot, ",")
	hedgeJoined := strings.Join(hedge, ",")
	h.routingSettingsMu.Lock()
	h.routingSettings = settings
	h.routingSettingsMu.Unlock()
	h.capabilitiesMu.Lock()
	h.excludedSpotCEXes = spotJoined
	h.excludedHedgeCEXes = hedgeJoined
	h.spotBlockCode = spotBlockCode
	h.hedgeBlockCode = hedgeBlockCode
	h.capabilitiesMu.Unlock()
	h.rebuildRouteBook()
	h.broadcastAll()
}

func (h *LiveHub) capabilityBlockCodes() (string, string) {
	h.capabilitiesMu.RLock()
	defer h.capabilitiesMu.RUnlock()
	return h.spotBlockCode, h.hedgeBlockCode
}

func routingSettingsEqual(a, b transactionalRoutingSettings) bool {
	if a.FiatCurrency != b.FiatCurrency || a.AmountSource != b.AmountSource || a.TradeMode != b.TradeMode || a.TargetDirection != b.TargetDirection || a.FeeTier != b.FeeTier || a.CoupledHedge != b.CoupledHedge || a.ConfigVersion != b.ConfigVersion {
		return false
	}
	if a.AmountFiat == nil || b.AmountFiat == nil {
		return a.AmountFiat == nil && b.AmountFiat == nil
	}
	return *a.AmountFiat == *b.AmountFiat
}

func (h *LiveHub) transactionalRoutingSettings() transactionalRoutingSettings {
	h.routingSettingsMu.RLock()
	defer h.routingSettingsMu.RUnlock()
	return h.routingSettings
}

// subscribe registers a new WebSocket client with a CEX preference.
func (h *LiveHub) subscribe(sub liveSubscription) chan []byte {
	ch := make(chan []byte, 8)
	h.subsMu.Lock()
	h.subscribers[ch] = sub
	h.subsMu.Unlock()
	appMetrics.incWSClient()
	return ch
}

// unsubscribe removes a client and closes its channel.
func (h *LiveHub) unsubscribe(ch chan []byte) {
	h.subsMu.Lock()
	delete(h.subscribers, ch)
	h.subsMu.Unlock()
	appMetrics.decWSClient()
	close(ch)
}

// broadcastForCex broadcasts to all subscribers that use the given CEX,
// regardless of their other settings. Called on every price tick.
func (h *LiveHub) broadcastForCex(cex string) {
	// Market ticks are intentionally not route-book events. The next snapshot
	// captures the new reference price and triggers one atomic rebuild.
}

// broadcastForConfig serializes the cached book for matching subscribers.
func (h *LiveHub) broadcastForConfig(sub liveSubscription) {
	price := getCexPrice(sub.cex)
	data := h.computePayload(price, sub)
	if data == nil {
		return
	}
	appMetrics.observeBroadcast()
	h.subsMu.Lock()
	for ch, s := range h.subscribers {
		if s == sub {
			select {
			case ch <- data:
			default: // drop if subscriber is too slow
			}
		}
	}
	h.subsMu.Unlock()
}

// broadcastAll broadcasts to every subscriber grouped by their config.
// Called after offer data changes (new snapshot).
func (h *LiveHub) broadcastAll() {
	// Collect unique configs among active subscribers
	h.subsMu.Lock()
	configSet := make(map[liveSubscription]struct{}, 4)
	for _, sub := range h.subscribers {
		configSet[sub] = struct{}{}
	}
	h.subsMu.Unlock()

	// Always include the default so the first push broadcasts even before any subscriber
	if len(configSet) == 0 {
		configSet[liveSubscription{cex: defaultCEX}] = struct{}{}
	}

	for sub := range configSet {
		h.broadcastForConfig(sub)
	}
}

// parseExcludedCEXes splits the comma-joined excluded CEX string back into a slice.
func parseExcludedCEXes(joined string) []string {
	if joined == "" {
		return nil
	}
	return strings.Split(joined, ",")
}

// buildOutOffers computes the immutable enriched route book. It is called only
// by rebuildRouteBook, never by REST or websocket request parameters.
func (h *LiveHub) buildOutOffers(settings transactionalRoutingSettings) []liveOutOffer {
	offers := h.getOffers()
	h.offersMu.RLock()
	lc := h.lifecycle
	h.offersMu.RUnlock()
	policySpotCEXes, policyHedgeCEXes := h.capabilityExclusions()
	spotBlockCode, hedgeBlockCode := h.capabilityBlockCodes()
	excludedSpotCEXes := policySpotCEXes
	excludedHedgeCEXes := policyHedgeCEXes
	result := make([]liveOutOffer, 0, len(offers))
	for _, o := range offers {
		offerFiat := o.FiatCurrency
		if offerFiat == "" {
			offerFiat = "EUR" // compatibility with pre-multi-fiat snapshot payloads
		}
		offerPrice := o.ReferencePrice
		if offerPrice <= 0 {
			// Keep old snapshots visible for analytics. Route resolution still
			// fails closed below because the captured reference is absent.
			offerPrice = getCexPrice(defaultCEX)
		}
		pct := computeDirectionalPremiumPct(o.Direction, o.Price, offerPrice)
		btcSize := selectBTCTradeSize(o.BTCMax, o.BTCMin)
		tradeCostPct, netPremium, bd := computeNetPremiumFieldsFull(pct, btcSize, offerPrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier, settings.CoupledHedge, o.SecurityDepositPct)
		manualOptions := computeManualRouteOptions(btcSize, offerPrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier)
		var selectedRoute *resolvedRoute
		resolution := routeResolution{Status: "resolved"}
		side := marketSideForOffer(o.Direction)
		switch {
		case settings.ConfigVersion <= 0 || settings.FiatCurrency == "" || settings.AmountFiat == nil || *settings.AmountFiat <= 0:
			resolution = blockedRoute("incomplete_settings", "Transactional routing settings are incomplete; save a positive fiat amount.")
		case !strings.EqualFold(offerFiat, settings.FiatCurrency):
			resolution = outOfScopeRoute("fiat_currency", "Offer fiat currency does not match the configured routing currency.")
		case side != settings.TargetDirection:
			resolution = outOfScopeRoute("target_direction", "Offer side does not match the configured target direction.")
		case pct <= 0:
			resolution = outOfScopeRoute("non_positive_premium", "Offer does not have a positive raw premium in this snapshot.")
		case o.ReferencePrice <= 0:
			resolution = blockedRoute("missing_reference_price", "Snapshot reference price is unavailable.")
		case settings.TradeMode == tradecost.TradeModeHedgelessDoubleCollateral && side != "bid":
			resolution = blockedRoute("unsupported_trade_mode_side", "Hedgeless routing is supported only for bid-side offers.")
		default:
			routeSize, ok := routeSizeForSettings(o, o.ReferencePrice, settings)
			if !ok {
				resolution = blockedRoute("amount_below_minimum", "Configured fiat amount is below the offer minimum.")
				break
			}
			var routeBD tradecost.CostBreakdown
			if settings.TradeMode == tradecost.TradeModeHedgelessDoubleCollateral {
				if hedgeless := computeHedgelessOnlyBreakdown(pct, routeSize, o.ReferencePrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier, settings.CoupledHedge, o.SecurityDepositPct); hedgeless != nil {
					routeBD = *hedgeless
				}
			} else if settings.TradeMode == tradecost.TradeModeHedgefullSingleCollateral {
				_, _, routeBD = computeNetPremiumFieldsFull(pct, routeSize, o.ReferencePrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier, settings.CoupledHedge, o.SecurityDepositPct)
			} else {
				resolution = blockedRoute("unsupported_trade_mode_side", "Configured trade mode or offer side is unsupported.")
				break
			}
			selectedRoute = resolvedRouteFromBreakdown(routeBD, offerFiat, settings)
			if selectedRoute == nil {
				spot := computeHedgelessOnlyBreakdown(pct, routeSize, o.ReferencePrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier, settings.CoupledHedge, o.SecurityDepositPct)
				if settings.TradeMode == tradecost.TradeModeHedgefullSingleCollateral && spot != nil {
					code := "no_eligible_hedge_provider"
					if hedgeBlockCode != "" {
						code = hedgeBlockCode
					}
					resolution = blockedRoute(code, "No provider has an eligible hedge leg for this snapshot.")
				} else {
					code := "no_eligible_spot_provider"
					if spotBlockCode != "" {
						code = spotBlockCode
					}
					resolution = blockedRoute(code, "No provider has an eligible spot leg for this snapshot.")
				}
			}
		}
		var hedgelessOnly *tradecost.CostBreakdown
		if bd.RouteCEX == "" {
			if only := computeHedgelessOnlyBreakdown(pct, btcSize, offerPrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier, settings.CoupledHedge, o.SecurityDepositPct); only != nil {
				if only.TradeDirection == "ask" {
					// Asks have no hedgeless trade mode; spot-only is the priced route.
					bd = *only
					tradeCostPct = only.TotalCostPct
					netPremium = only.EstimatedProfitPct
				} else {
					hedgelessOnly = only
				}
			}
		}

		// If the offer has a minimum amount below its full size, compute a third
		// breakdown at that minimum so the frontend can show the smallest viable trade.
		var bdMin *tradecost.CostBreakdown
		var hedgelessOnlyMin *tradecost.CostBreakdown
		var manualOptionsMin *tradecost.ManualRouteOptions
		var tcMin, npMin *float64
		if o.BTCMin != nil && *o.BTCMin > 0 && *o.BTCMin < btcSize {
			tc3, np3, bd3 := computeNetPremiumFieldsFull(pct, *o.BTCMin, offerPrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier, settings.CoupledHedge, o.SecurityDepositPct)
			bdMin = &bd3
			if bd3.RouteCEX == "" {
				hedgelessOnlyMin = computeHedgelessOnlyBreakdown(pct, *o.BTCMin, offerPrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier, settings.CoupledHedge, o.SecurityDepositPct)
			}
			options := computeManualRouteOptions(*o.BTCMin, offerPrice, o.Exchange, o.Direction, 0, excludedSpotCEXes, excludedHedgeCEXes, settings.FeeTier)
			manualOptionsMin = &options
			tcMin = &tc3
			npMin = &np3
		}

		result = append(result, liveOutOffer{
			VenueNodePubKey: o.VenueNodePubKey, VenueNodeName: o.VenueNodeName, VenueCoordinatorID: o.VenueCoordinatorID, SourceEventID: o.SourceEventID, SourceEventCreatedAt: o.SourceEventCreatedAt, ProtocolVersion: o.ProtocolVersion,
			ID:                     o.ID,
			Exchange:               o.Exchange,
			FiatCurrency:           o.FiatCurrency,
			Direction:              o.Direction,
			Price:                  o.Price,
			RawPremiumPct:          pct,
			PriceDiffPct:           pct,
			RefPrice:               offerPrice,
			TradeCostPct:           tradeCostPct,
			NetPremiumPct:          netPremium,
			EstimatedProfitBTC:     bd.EstimatedProfitBTC,
			EstimatedProfitFiat:    tradecost.Round2(bd.EstimatedProfitBTC * offerPrice),
			CostBreakdown:          bd,
			AbortCost:              tradecost.AbortCostFromBreakdown(bd),
			CostBreakdownMin:       bdMin,
			HedgelessOnlyBreakdown: hedgelessOnly,
			HedgelessOnlyMin:       hedgelessOnlyMin,
			ManualRouteOptions:     manualOptions,
			ManualRouteOptionsMin:  manualOptionsMin,
			TradeCostPctMin:        tcMin,
			NetPremiumPctMin:       npMin,
			BTCMin:                 o.BTCMin,
			BTCMax:                 o.BTCMax,
			FiatMin:                o.FiatMin,
			FiatMax:                o.FiatMax,
			VolumeDenomination:     o.VolumeDenomination,
			PaymentMethods:         o.PaymentMethods,
			OfferID:                o.OfferID,
			FirstSeen:              o.FirstSeen,
			LastSeen:               o.LastSeen,
			IsLive:                 true,
			PriceType:              o.PriceType,
			SellerRatingScore:      o.SellerRatingScore,
			SellerRatingConfidence: o.SellerRatingConfidence,
			SellerRatingRaw:        o.SellerRatingRaw,
			SellerRatingSignals:    o.SellerRatingSignals,
			CounterpartyStakeBTC:   o.CounterpartyStakeBTC,
			CounterpartyStakePct:   o.CounterpartyStakePct,
			Lifecycle:              lc[o.ID],
			ResolvedRoute:          selectedRoute,
			RouteResolution:        resolution,
			capInputs: liveCapInputs{
				offer: o, premiumPct: pct, btcSize: btcSize, refPrice: offerPrice,
				excludedSpotCEXes: excludedSpotCEXes, excludedHedgeCEXes: excludedHedgeCEXes,
				feeTier: settings.FeeTier, coupledHedge: settings.CoupledHedge,
			},
		})
	}
	return result
}

// withPositionCap prices the offer at the viewer's max position size. capFiat
// is in the offer's own currency, so the cap means the same amount of money
// in every fiat. An offer larger than the cap gets a capped scenario; an
// offer whose minimum is above the cap is marked not executable.
func withPositionCap(out liveOutOffer, capFiat float64) liveOutOffer {
	in := out.capInputs
	if capFiat <= 0 || in.refPrice <= 0 {
		return out
	}
	btcCap := capFiat / in.refPrice
	executable := cappedTradeIsExecutable(in.offer, btcCap, capFiat)
	out.CappedTradeExecutable = &executable
	if !executable || in.btcSize <= btcCap {
		return out
	}
	o := in.offer
	tc, np, bd := computeNetPremiumFieldsFull(in.premiumPct, btcCap, in.refPrice, o.Exchange, o.Direction, 0, in.excludedSpotCEXes, in.excludedHedgeCEXes, in.feeTier, in.coupledHedge, o.SecurityDepositPct)
	out.CostBreakdownCapped = &bd
	if bd.RouteCEX == "" {
		out.HedgelessOnlyCapped = computeHedgelessOnlyBreakdown(in.premiumPct, btcCap, in.refPrice, o.Exchange, o.Direction, 0, in.excludedSpotCEXes, in.excludedHedgeCEXes, in.feeTier, in.coupledHedge, o.SecurityDepositPct)
	}
	options := computeManualRouteOptions(btcCap, in.refPrice, o.Exchange, o.Direction, 0, in.excludedSpotCEXes, in.excludedHedgeCEXes, in.feeTier)
	out.ManualRouteOptionsCapped = &options
	abort := tradecost.AbortCostFromBreakdown(bd)
	out.AbortCostCapped = &abort
	out.TradeCostPctCapped = &tc
	out.NetPremiumPctCapped = &np
	profitBTC := bd.EstimatedProfitBTC
	profitFiat := tradecost.Round2(profitBTC * in.refPrice)
	out.EstimatedProfitBTCCapped = &profitBTC
	out.EstimatedProfitFiatCapped = &profitFiat
	return out
}

// computeOutOffers only filters the already-resolved book. The price and all
// routing-related subscription fields are deliberately ignored.
func (h *LiveHub) computeOutOffers(_ float64, sub liveSubscription) []liveOutOffer {
	h.bookMu.RLock()
	ready := h.bookReady
	revision := h.bookRevision
	book := append([]liveOutOffer(nil), h.book...)
	h.bookMu.RUnlock()
	if !ready {
		settings := h.transactionalRoutingSettings()
		settings.SnapshotRevision = 1
		settings.ResolvedAt = time.Now().UTC().Format(time.RFC3339Nano)
		book = h.buildOutOffers(settings)
	}
	if sub.fiat == "" {
		return book
	}
	filtered := make([]liveOutOffer, 0, len(book))
	for _, offer := range book {
		fiatCurrency := offer.FiatCurrency
		if fiatCurrency == "" {
			fiatCurrency = "EUR"
		}
		if strings.EqualFold(fiatCurrency, sub.fiat) {
			filtered = append(filtered, offer)
		}
	}
	if sub.capFiat <= 0 {
		return filtered
	}
	key := liveCapKey{fiat: strings.ToUpper(sub.fiat), capFiat: sub.capFiat}
	if ready {
		if cached, ok := h.cachedCappedBook(revision, key); ok {
			return cached
		}
	}
	// Every offer here is in sub.fiat, the currency the cap is expressed in.
	capped := make([]liveOutOffer, len(filtered))
	for i, offer := range filtered {
		capped[i] = withPositionCap(offer, sub.capFiat)
	}
	if ready {
		h.storeCappedBook(revision, key, capped)
	}
	return capped
}

// maxPositionCapFiat bounds the ?max_fiat_limit= a viewer may send.
const maxPositionCapFiat = 1e9

// queryMaxFiatLimit reads the viewer's max position size (?max_fiat_limit=),
// an amount in the request's fiat. It is rounded to whole units so near-equal
// caps share one cached view; 0 means no cap.
func queryMaxFiatLimit(r *http.Request) float64 {
	v, err := strconv.ParseFloat(r.URL.Query().Get("max_fiat_limit"), 64)
	if err != nil || math.IsNaN(v) || v < 1 {
		return 0
	}
	return math.Round(math.Min(v, maxPositionCapFiat))
}

type liveCapKey struct {
	fiat    string
	capFiat float64
}

// maxCappedBooks bounds the per-revision cache; caps are viewer input.
const maxCappedBooks = 32

func (h *LiveHub) cachedCappedBook(revision int64, key liveCapKey) ([]liveOutOffer, bool) {
	h.cappedMu.Lock()
	defer h.cappedMu.Unlock()
	if h.cappedRevision != revision {
		return nil, false
	}
	book, ok := h.cappedBooks[key]
	if !ok {
		return nil, false
	}
	return append([]liveOutOffer(nil), book...), true
}

func (h *LiveHub) storeCappedBook(revision int64, key liveCapKey, book []liveOutOffer) {
	h.cappedMu.Lock()
	defer h.cappedMu.Unlock()
	if h.cappedRevision != revision || h.cappedBooks == nil || len(h.cappedBooks) >= maxCappedBooks {
		h.cappedRevision = revision
		h.cappedBooks = make(map[liveCapKey][]liveOutOffer)
	}
	h.cappedBooks[key] = append([]liveOutOffer(nil), book...)
}

// maxCachedPayloads bounds the serialized books kept per revision. Each is the
// full book as JSON (~17 MB at 7k offers in Dec 2026); the public monitor uses
// one or two configs, so the bound only matters for unusual viewer caps.
const maxCachedPayloads = 4

// livePayload is one subscription's serialized book; ready closes once data is
// set, so concurrent requests for the same config wait instead of each
// marshalling their own copy.
type livePayload struct {
	ready chan struct{}
	data  []byte
}

// computePayload returns the JSON payload for a subscription config. The book
// only changes on rebuild, so one marshal per (revision, config) serves every
// REST request, websocket connect and broadcast until the next rebuild.
// Re-marshalling per request held several 17 MB copies at once under the
// public monitor's polling and OOM-killed the server at its 384M limit.
// Returns nil if marshalling fails and no earlier payload exists.
func (h *LiveHub) computePayload(price float64, sub liveSubscription) []byte {
	h.bookMu.RLock()
	ready := h.bookReady
	revision := h.bookRevision
	h.bookMu.RUnlock()
	if !ready {
		return h.marshalPayload(price, sub)
	}

	h.payloadMu.Lock()
	if h.payloadRevision != revision || h.payloads == nil {
		stale := make(map[liveSubscription][]byte, len(h.payloads))
		for key, entry := range h.payloads {
			select {
			case <-entry.ready:
				if entry.data != nil {
					stale[key] = entry.data
				}
			default: // still marshalling an outdated revision; drop it
			}
		}
		h.payloadRevision = revision
		h.payloads = make(map[liveSubscription]*livePayload)
		h.stalePayloads = stale
	}
	if entry, ok := h.payloads[sub]; ok {
		h.payloadMu.Unlock()
		<-entry.ready
		if entry.data != nil {
			return entry.data
		}
		return h.cachedPayload(sub)
	}
	if len(h.payloads) >= maxCachedPayloads {
		h.payloadMu.Unlock()
		return h.marshalPayload(price, sub)
	}
	entry := &livePayload{ready: make(chan struct{})}
	h.payloads[sub] = entry
	h.payloadMu.Unlock()

	entry.data = h.marshalPayload(price, sub)
	close(entry.ready)
	if entry.data == nil {
		h.payloadMu.Lock()
		if h.payloads[sub] == entry {
			delete(h.payloads, sub)
		}
		h.payloadMu.Unlock()
		return h.cachedPayload(sub)
	}
	h.payloadMu.Lock()
	if h.payloadRevision == revision {
		delete(h.stalePayloads, sub)
	}
	h.payloadMu.Unlock()
	return entry.data
}

// marshalPayload serializes the current book for sub without caching.
func (h *LiveHub) marshalPayload(price float64, sub liveSubscription) []byte {
	internal := h.computeOutOffers(price, sub)
	result := make([]liveOfferAPI, 0, len(internal))
	for _, offer := range internal {
		result = append(result, buildLiveOfferAPI(offer, sub))
	}
	data, err := json.Marshal(result)
	if err != nil {
		fmt.Printf("[LiveHub] marshal error: %v\n", err)
		return nil
	}
	return data
}

// cachedPayload returns the last successfully marshalled payload for sub, from
// the current revision or the one before it.
func (h *LiveHub) cachedPayload(sub liveSubscription) []byte {
	h.payloadMu.Lock()
	defer h.payloadMu.Unlock()
	if entry, ok := h.payloads[sub]; ok {
		select {
		case <-entry.ready:
			if entry.data != nil {
				return entry.data
			}
		default:
		}
	}
	return h.stalePayloads[sub]
}

func handleLiveOfferLifecycleREST(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid offer id", http.StatusBadRequest)
		return
	}

	hub.offersMu.RLock()
	if pts, ok := hub.lifecycle[id]; ok {
		hub.offersMu.RUnlock()
		if pts == nil {
			pts = []LifecyclePoint{}
		}
		writeJSON(w, pts)
		return
	}
	hub.offersMu.RUnlock()

	lifecycle := fetchOfferLifecycle(r.Context(), []int64{id})
	pts := lifecycle[id]
	if pts == nil {
		pts = []LifecyclePoint{}
	}
	writeJSON(w, pts)
}

// handleLiveOffersWS is the WebSocket handler. It sends the current state
// immediately on connect, then streams every subsequent broadcast.
// Routing query parameters are intentionally ignored; only fiat filtering is
// client-controlled.
func handleLiveOffersWS(w http.ResponseWriter, r *http.Request) {
	// Capture the hub before the upgrade so the handler stays on one hub
	// even if tests swap the global between connection setup and teardown.
	liveHub := hub

	sub := liveSubscription{
		cex:     queryCex(r),
		fiat:    queryFiat(r),
		capFiat: queryMaxFiatLimit(r),
	}

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		fmt.Printf("[LiveWS] upgrade error: %v\n", err)
		return
	}
	defer ws.Close()

	ch := liveHub.subscribe(sub)
	defer liveHub.unsubscribe(ch)

	// Respond to pings so the browser doesn't drop the connection.
	ws.SetPongHandler(func(string) error {
		ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	// Read loop — needed to process control frames (ping/close) from the client.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()

	// Send current state immediately on connect.
	if payload := liveHub.computePayload(getCexPrice(sub.cex), sub); payload != nil {
		if err := ws.WriteMessage(websocket.TextMessage, payload); err != nil {
			return
		}
	}

	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-done:
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if err := ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ping.C:
			if err := ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

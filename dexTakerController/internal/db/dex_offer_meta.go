package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// VenueIntent survives an ambiguous response or a lost receipt. The venue
// may have accepted the request even when the caller returned an error.
type VenueIntent struct {
	Exchange  string    `json:"exchange"`
	Reference string    `json:"reference"`
	StartedAt time.Time `json:"started_at"`
}

// WalletFundingIntent identifies the exact signed spend before publication.
// Keep it separate from the DEX take receipt and wallet confirmation.
type WalletFundingIntent struct {
	Label     string `json:"label"`
	TxID      string `json:"txid"`
	Address   string `json:"address"`
	AmountSat int64  `json:"amount_sat"`
	FeeSat    int64  `json:"fee_sat"`
}

// DexOfferMeta is the structured DexOfferCreation JSON used by bid tradeflow and dexrelay.
type DexOfferMeta struct {
	WalletFunding      *WalletFundingIntent `json:"wallet_funding_intent,omitempty"`
	RefundHedge        *RefundHedge         `json:"refund_hedge,omitempty"`
	AwaitingBuyerSince *time.Time           `json:"awaiting_buyer_since,omitempty"`
	TakeIntent         *VenueIntent         `json:"take_intent,omitempty"`
	ReleaseIntent      *VenueIntent         `json:"release_intent,omitempty"`
	SelectedOffer      json.RawMessage      `json:"selected_offer,omitempty"`
	ResolvedRoute      *ResolvedRoute       `json:"resolved_route,omitempty"`
	LNDReceiveAddress  string               `json:"lnd_receive_address,omitempty"`
	CexWithdrawal      *CexWithdrawalMeta   `json:"cex_withdrawal,omitempty"`
	Execution          map[string]any       `json:"execution,omitempty"`
	TradeflowAt        *time.Time           `json:"tradeflow_at,omitempty"`
	// TradeflowOrder is an opaque JSON snapshot of the tradeflow.Order that started
	// this row, stashed at creation so the healthcheck recovery worker can rebuild
	// the original parameters (hedge venue/side/notional, provider, …) and resume a
	// stuck cycle. The db package only carries the bytes — it does not import tradeflow.
	TradeflowOrder json.RawMessage `json:"tradeflow_order,omitempty"`
	// BisqExecution is the versioned Bisq v1 quote, limits, and stage metadata.
	BisqExecution *BisqExecutionPlan `json:"bisq_execution,omitempty"`
	// HedgeAttempts is the durable log of hedge placements for this trade. Each
	// attempt's client order id is recorded BEFORE the order is sent, so a
	// timed-out or crashed placement can still be reconciled by id — and so
	// recovery can prove a fill belongs to THIS trade instead of attributing
	// another trade's aggregate position to it.
	HedgeAttempts []HedgeAttemptMeta `json:"hedge_attempts,omitempty"`
	// PurchaseSentAt is saved before the BTC purchase is sent.
	PurchaseSentAt *time.Time `json:"purchase_sent_at,omitempty"`
	// Transfer is nil on trades that were hedged before transfers were logged.
	Transfer *TransferLog `json:"transfer,omitempty"`
	// CheckingSince is set while the result of an exchange step is not known.
	CheckingSince *time.Time `json:"checking_since,omitempty"`
	// HedgeCloseAttempts is the durable log of reduce-only hedge closes for
	// this trade, mirroring HedgeAttempts. Each attempt's client order id is
	// recorded BEFORE the close order is sent, so a timed-out or crashed
	// close can be reconciled by id on the next healthcheck tick instead of
	// being blindly re-placed, and so settlement can prove the trade's own
	// exposure is flat before marking the transaction complete.
	HedgeCloseAttempts []HedgeAttemptMeta `json:"hedge_close_attempts,omitempty"`
	// ReviewResolutions lists what operators decided while this trade was parked.
	ReviewResolutions []ReviewResolution `json:"review_resolutions,omitempty"`
}

// RefundHedge is the new hedge for BTC that came back from a DEX trade after its first
// hedge was closed.
type RefundHedge struct {
	Proof     string             `json:"proof"` // that the BTC is back
	SizeBTC   float64            `json:"size_btc"`
	StartedAt time.Time          `json:"started_at"`
	Attempts  []HedgeAttemptMeta `json:"attempts,omitempty"`
	OpenBTC   float64            `json:"open_btc,omitempty"`
	// Done is set once the hedge is open or was given up. The operator does the rest.
	Done bool `json:"done,omitempty"`
}

// HedgeAccountIdentity pins the exchange API key and (when supported by the
// venue) the verified underlying exchange account/portfolio that owns a
// trade's futures hedge. Settlement and recovery must target this exact
// account rather than whatever API key happens to be preferred later.
type HedgeAccountIdentity struct {
	APIKeyID        uint   `json:"api_key_id,omitempty"`
	KeyFingerprint  string `json:"key_fingerprint,omitempty"`
	AccountID       string `json:"account_id,omitempty"`
	AccountIDSource string `json:"account_id_source,omitempty"`
}

// IsPinned reports whether any exchange credential or account identity field is set.
func (h *HedgeAccountIdentity) IsPinned() bool {
	if h == nil {
		return false
	}
	return h.APIKeyID > 0 || strings.TrimSpace(h.KeyFingerprint) != "" || strings.TrimSpace(h.AccountID) != ""
}

// APIKeyFingerprint returns a non-secret deterministic fingerprint of an API key.
func APIKeyFingerprint(apiKey string) string {
	trimmed := strings.TrimSpace(apiKey)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:16])
}

// HedgeAttemptMeta records one hedge placement attempt for order-level
// reconciliation. ClientOrderID is written before placement; OrderID is
// attached when the venue acknowledges the order.
type HedgeAttemptMeta struct {
	Attempt         int                   `json:"attempt"`
	ClientOrderID   string                `json:"client_order_id"`
	OrderID         string                `json:"order_id,omitempty"`
	Venue           string                `json:"venue,omitempty"`
	Instrument      string                `json:"instrument,omitempty"`
	Account         *HedgeAccountIdentity `json:"account,omitempty"`
	SizeBTC         float64               `json:"size_btc,omitempty"` // Open attempts only; can be below the planned notional.
	At              string                `json:"at,omitempty"`
	FirstNotFoundAt *time.Time            `json:"first_not_found_at,omitempty"`
	// Empty is set once the exchange proved that an open attempt opened nothing.
	Empty bool `json:"empty,omitempty"`
}

// TransferLog lists the transfers from the exchange that were started. It is saved
// together with the hedge, so a log without attempts proves that no BTC was sent.
type TransferLog struct {
	Attempts []TransferAttempt `json:"attempts,omitempty"`
}

// TransferAttempt is one transfer. RequestID is saved before the transfer is sent.
type TransferAttempt struct {
	RequestID string    `json:"request_id"`
	At        time.Time `json:"at"`
	// Refused is set once the exchange proved that it did not accept the transfer.
	Refused bool `json:"refused,omitempty"`
}

// ResolvedRoute is the immutable execution route selected by Unified API and
// persisted with the transaction for relay and recovery. It contains no DEX
// routing matrix: consumers use Settlement exactly as supplied.
type ResolvedRoute struct {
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
	CostInputs             RouteCostInputs `json:"cost_inputs"`
}

type RouteCostInputs struct {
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

func (r ResolvedRoute) ValidForExecution() bool {
	if r.ConfigVersion <= 0 || r.Provider == "" || r.BTCAmount <= 0 || r.RequiredCapital <= 0 || r.RoutingFeeAllowanceSat < 0 || r.CEXWithdrawalFeeBTC < 0 || r.SwapSafetyHeadroomBTC < 0 {
		return false
	}
	switch r.Settlement {
	case "onchain_direct", "onchain_hub", "onchain_swap":
		return true
	default:
		return false
	}
}

// ValidateAuthoritativeSnapshot applies the stricter contract required at
// public pre-trade and execution boundaries. ValidForExecution intentionally
// remains compatible with routes already persisted by older deployments so
// recovery workers can finish in-flight transactions.
func (r ResolvedRoute) ValidateAuthoritativeSnapshot() error {
	if !r.ValidForExecution() || r.SnapshotRevision <= 0 {
		return fmt.Errorf("base execution fields and snapshot_revision must be valid")
	}
	if _, err := time.Parse(time.RFC3339Nano, r.ResolvedAt); err != nil {
		return fmt.Errorf("resolved_at must be an RFC3339 timestamp")
	}
	r.TargetDirection = strings.ToLower(strings.TrimSpace(r.TargetDirection))
	r.MarketSide = strings.ToLower(strings.TrimSpace(r.MarketSide))
	if (r.MarketSide != "bid" && r.MarketSide != "ask") || r.TargetDirection != r.MarketSide {
		return fmt.Errorf("target_direction and market_side must match and be bid or ask")
	}
	if strings.TrimSpace(r.FiatCurrency) == "" || r.FiatAmount <= 0 || r.RequiredBTCLiquidity < 0 || r.SecurityDepositBTC < 0 || r.TotalCostBTC < 0 || r.TotalCostPercent < 0 {
		return fmt.Errorf("fiat, BTC liquidity, deposit, and cost fields must be valid")
	}
	cost := r.CostInputs
	if cost.ReferencePrice <= 0 || cost.FeeTier != "economic" || cost.FundingCostAvailable || cost.ProjectedFundingFeeBTC != 0 ||
		cost.SpotTakerFeeBTC < 0 || cost.WithdrawalFeeBTC < 0 || cost.HedgeOpenFeeBTC < 0 || cost.HedgeCloseFeeBTC < 0 ||
		cost.DEXFeeBTC < 0 || cost.MinerFeeBTC < 0 || cost.ConversionFeeBTC < 0 {
		return fmt.Errorf("cost_inputs do not match the executable economic-fee policy")
	}
	wantHub := r.Settlement == "onchain_hub" || r.Settlement == "onchain_swap"
	wantLightning := r.Settlement == "onchain_swap"
	if r.NeedsHub != wantHub || r.NeedsLightning != wantLightning {
		return fmt.Errorf("needs_hub and needs_lightning do not match settlement %q", r.Settlement)
	}
	switch r.TradeMode {
	case "hedgefull_single_collateral":
		if strings.TrimSpace(r.HedgeVenue) == "" || r.HedgeNotional <= 0 || r.Leverage <= 0 {
			return fmt.Errorf("hedgefull route requires hedge venue, notional, and leverage")
		}
		if (r.MarketSide == "bid" && r.HedgeSide != "short") || (r.MarketSide == "ask" && r.HedgeSide != "long") {
			return fmt.Errorf("hedge_side does not match market_side")
		}
	case "hedgeless_double_collateral":
		if r.MarketSide != "bid" || r.RequiredBTCLiquidity <= 0 || r.HedgeVenue != "" || r.HedgeSide != "" || r.HedgeNotional != 0 {
			return fmt.Errorf("hedgeless route must be bid-side, funded with BTC liquidity, and contain no hedge leg")
		}
	default:
		return fmt.Errorf("unsupported trade_mode %q", r.TradeMode)
	}
	if (wantLightning || r.TradeMode == "hedgeless_double_collateral") && r.RequiredBTCLiquidity+1e-12 < r.BTCAmount+r.SecurityDepositBTC {
		return fmt.Errorf("required_btc_liquidity must cover btc_amount plus security_deposit_btc")
	}
	return nil
}

func (r ResolvedRoute) ValidAuthoritativeSnapshot() bool {
	return r.ValidateAuthoritativeSnapshot() == nil
}

func (r ResolvedRoute) UsesHub() bool {
	return r.Settlement == "onchain_hub" || r.Settlement == "onchain_swap"
}
func (r ResolvedRoute) UsesLightning() bool { return r.Settlement == "onchain_swap" }
func (r ResolvedRoute) IsDirect() bool      { return r.Settlement == "onchain_direct" }

// HubFundingFeeSats reserves the wallet hop of a two-hop on-chain quote.
// txrouting prices both hops at the same per-transaction miner fee.
func (r *ResolvedRoute) HubFundingFeeSats() int64 {
	if r == nil || r.Settlement != "onchain_hub" {
		return 0
	}
	sats := math.Round(r.CostInputs.MinerFeeBTC * 1e8)
	if !(sats >= 2 && sats <= 21_000_000*1e8) {
		return 0
	}
	return int64(sats) / 2
}

// CexWithdrawalMeta tracks the CEX→LND withdrawal leg for confirmation polling.
type CexWithdrawalMeta struct {
	WithdrawalID    string `json:"withdrawal_id"`
	ClientRequestID string `json:"client_request_id,omitempty"`
	Provider        string `json:"provider"`
	TxHash          string `json:"tx_hash,omitempty"`
	Confirmations   int    `json:"confirmations,omitempty"`
}

// CexToDexRelayDetails records the LND→DEX on-chain (or LN) relay leg.
type CexToDexRelayDetails struct {
	FeeSat         int64     `json:"fee_sat,omitempty"`
	TxID           string    `json:"txid,omitempty"`
	PaymentHash    string    `json:"payment_hash,omitempty"`
	AmountSat      int64     `json:"amount_sat"`
	SatPerVbyte    int64     `json:"sat_per_vbyte,omitempty"`
	DepositAddress string    `json:"deposit_address,omitempty"`
	Invoice        string    `json:"invoice,omitempty"`
	PaymentMethod  string    `json:"payment_method,omitempty"`
	SentAt         time.Time `json:"sent_at"`
}

// ParseDexOfferCreation unmarshals DexOfferCreation JSON into DexOfferMeta.
func ParseDexOfferCreation(raw json.RawMessage) (DexOfferMeta, error) {
	if len(raw) == 0 {
		return DexOfferMeta{}, nil
	}
	var meta DexOfferMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return DexOfferMeta{}, fmt.Errorf("parse DexOfferCreation: %w", err)
	}
	return meta, nil
}

// MarshalDexOfferCreation encodes DexOfferMeta as JSON for storage.
func MarshalDexOfferCreation(meta DexOfferMeta) (json.RawMessage, error) {
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("marshal DexOfferCreation: %w", err)
	}
	return raw, nil
}

// OfferID returns the linked DEX offer id from execution or selected_offer.
func (m DexOfferMeta) OfferID() string {
	if id := stringFieldMap(m.Execution, "offer_id"); id != "" {
		return id
	}
	if len(m.SelectedOffer) == 0 {
		return ""
	}
	var flat struct {
		OfferID string `json:"offer_id"`
	}
	if err := json.Unmarshal(m.SelectedOffer, &flat); err == nil && flat.OfferID != "" {
		return flat.OfferID
	}
	var nested struct {
		OfferID *string `json:"offer_id"`
	}
	if err := json.Unmarshal(m.SelectedOffer, &nested); err == nil && nested.OfferID != nil {
		return strings.TrimSpace(*nested.OfferID)
	}
	return ""
}

// Exchange returns the DEX venue slug from execution or selected_offer.
func (m DexOfferMeta) Exchange() string {
	if ex := stringFieldMap(m.Execution, "exchange"); ex != "" {
		return ex
	}
	if len(m.SelectedOffer) == 0 {
		return ""
	}
	var flat struct {
		Exchange string `json:"exchange"`
	}
	if err := json.Unmarshal(m.SelectedOffer, &flat); err == nil && flat.Exchange != "" {
		return flat.Exchange
	}
	return ""
}

// ContractID returns HodlHodl contract_id or Bisq/RoboSats trade/position id from execution.
func (m DexOfferMeta) ContractID() string {
	if id := stringFieldMap(m.Execution, "contract_id"); id != "" {
		return id
	}
	if id := stringFieldMap(m.Execution, "trade_id"); id != "" {
		return id
	}
	if id := stringFieldMap(m.Execution, "position_id"); id != "" {
		if stringFieldMap(m.Execution, "exchange") == "robosats" {
			if ref := stringFieldMap(m.Execution, "robosats_trade_ref"); ref != "" {
				return ref
			}
			if coord := firstNonEmpty(stringFieldMap(m.Execution, "coordinator_id"), selectedOfferString(m.SelectedOffer, "venue_coordinator_id")); coord != "" {
				return coord + ":" + id
			}
		}
		return id
	}
	if stringFieldMap(m.Execution, "exchange") == "mostro" {
		if ref := stringFieldMap(m.Execution, "mostro_trade_ref"); ref != "" {
			return ref
		}
		return stringFieldMap(m.Execution, "offer_id")
	}
	contract, ok := m.Execution["contract"].(map[string]any)
	if ok {
		if id := stringFieldMap(contract, "id"); id != "" {
			return id
		}
	}
	return ""
}

// EscrowOrDepositAddress returns the on-chain deposit target from execution if present.
func (m DexOfferMeta) EscrowOrDepositAddress() string {
	if addr := stringFieldMap(m.Execution, "escrow_address"); addr != "" {
		return addr
	}
	if addr := stringFieldMap(m.Execution, "deposit_address"); addr != "" {
		return addr
	}
	return ""
}

// LNInvoice returns a BOLT11 invoice from execution when the offer requires lightning.
func (m DexOfferMeta) LNInvoice() string {
	return stringFieldMap(m.Execution, "invoice")
}

// HasRelayCompleted reports whether CexToDexWithdrawalTxDetails already records a sent relay.
func HasRelayCompleted(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var details CexToDexRelayDetails
	if err := json.Unmarshal(raw, &details); err != nil {
		return false
	}
	return strings.TrimSpace(details.TxID) != "" || strings.TrimSpace(details.PaymentHash) != ""
}

// HasBisqEasyDelivery binds a completed venue notification to the exact
// trade and wallet receipt. An unrelated txid or failed notification is not proof.
func (m DexOfferMeta) HasBisqEasyDelivery(raw json.RawMessage) bool {
	id := m.ContractID()
	var receipt CexToDexRelayDetails
	if id == "" || m.Execution["bisq2_fiat_confirmed"] != id || m.ResolvedRoute == nil ||
		json.Unmarshal(raw, &receipt) != nil || receipt.AmountSat <= 0 || receipt.AmountSat != int64(math.Round(m.ResolvedRoute.BTCAmount*1e8)) {
		return false
	}
	proof := stringFieldMap(m.Execution, "bisq2_delivery_proof")
	if proof == "" {
		return false
	}
	switch receipt.PaymentMethod {
	case "onchain":
		return receipt.TxID == proof && receipt.DepositAddress != "" && receipt.DepositAddress == m.EscrowOrDepositAddress()
	case "lightning":
		return receipt.PaymentHash == proof && receipt.Invoice != "" && receipt.Invoice == m.LNInvoice()
	}
	return false
}

// DexPlatformFromSlug maps a frontend/API exchange slug to DexPlatform.
func DexPlatformFromSlug(slug string) DexPlatform {
	switch strings.ToLower(strings.TrimSpace(slug)) {
	case "bisq":
		return DexBisq
	case "bisq2":
		return DexBisq2
	case "hodlhodl":
		return DexHodlHodl
	case "robosats":
		return DexRoboSats
	case "peachbitcoin":
		return DexPeachBitcoin
	case "mostro":
		return DexMostro
	default:
		return DexPlatform(slug)
	}
}

// CexExchangeFromProvider maps a CEX provider slug to CexExchange.
func CexExchangeFromProvider(provider string) CexExchange {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "binance":
		return CexBinance
	case "kraken":
		return CexKraken
	case "coinbase":
		return CexCoinbase
	case "bybit":
		return CexBybit
	case "okx":
		return CexOKX
	case "bitfinex":
		return CexBitfinex
	case "gemini":
		return CexGemini
	case "bitstamp":
		return CexBitStamp
	default:
		return CexExchange(provider)
	}
}

// WithdrawalConfirmationsMet is true when the CEX withdrawal has at least one on-chain confirmation.
func WithdrawalConfirmationsMet(confirmations int) bool {
	return confirmations >= 1
}

func stringFieldMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case *string:
		if t == nil {
			return ""
		}
		return strings.TrimSpace(*t)
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

func selectedOfferString(raw json.RawMessage, key string) string {
	if len(raw) == 0 {
		return ""
	}
	var offer map[string]any
	if json.Unmarshal(raw, &offer) != nil {
		return ""
	}
	return stringFieldMap(offer, key)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

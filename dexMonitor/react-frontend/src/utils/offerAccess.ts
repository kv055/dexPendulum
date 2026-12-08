import type { AbortCostBreakdown, CostBreakdown, Offer, PastProfitableOrder, PremiumFilterMode, SellerRatingConfidence, TradeMode } from '../types';

const SELLER_RATING_CONFIDENCES: readonly SellerRatingConfidence[] = [
  'feedback_verified',
  'feedback_new',
  'stake_bonded',
  'reputation_bonded',
  'account_signing',
  'unavailable',
];

export function asSellerRatingConfidence(value: unknown): SellerRatingConfidence | null {
  return typeof value === 'string' && (SELLER_RATING_CONFIDENCES as readonly string[]).includes(value)
    ? value as SellerRatingConfidence
    : null;
}

export function asJsonObject(value: unknown): Record<string, unknown> | null {
  if (value == null || value === '') return null;
  let parsed: unknown = value;
  if (typeof value === 'string') {
    try {
      parsed = JSON.parse(value) as unknown;
    } catch {
      return null;
    }
  }
  if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
    return parsed as Record<string, unknown>;
  }
  return null;
}

export function getOfferPrice(offer: Offer): number {
  return offer.pricing?.offer_price ?? offer.pricing?.avg_offer_price ?? offer.price ?? 0;
}

export function getRawPremiumPercent(offer: Offer): number | null {
  return offer.pricing?.raw_premium_percent ?? offer.pricing?.avg_premium_percent ?? offer.raw_premium_percent ?? offer.price_diff_percent ?? null;
}

/**
 * The premium the Live filters rank and filter by. Net modes follow the trade
 * mode the offers list prices with, so a filter never hides a row the list
 * shows as profitable.
 */
export function getPremiumMetricValue(offer: Offer, mode: PremiumFilterMode, tradeMode?: TradeMode): number | null {
  switch (mode) {
    case 'net_full':
      return getNetPremiumPercent(offer, false, tradeMode);
    case 'net_capped':
      return getNetPremiumPercent(offer, true, tradeMode);
    case 'raw':
    default:
      return getRawPremiumPercent(offer);
  }
}

/** Maps the live premium filter mode to the trade-size scenario used for net profit fiat. */
export function profitScenarioForPremiumMode(mode: PremiumFilterMode): ScenarioKind {
  return mode === 'net_capped' ? 'capped' : 'full';
}

export function getRefPrice(offer: Offer): number | null {
  return offer.pricing?.ref_price ?? offer.pricing?.avg_ref_price ?? offer.ref_price ?? null;
}

export function getPriceType(offer: Offer): string | null {
  return offer.pricing?.price_type ?? offer.price_type ?? null;
}

export function getBtcMin(offer: Offer): number | null {
  return offer.volume_limits?.btc_min ?? offer.btc_min ?? null;
}

export function getBtcMax(offer: Offer): number | null {
  return offer.volume_limits?.btc_max ?? offer.btc_max ?? null;
}

export function getFiatMin(offer: Offer): number | null {
  return offer.volume_limits?.fiat_min ?? (getBtcMin(offer) != null ? getBtcMin(offer)! * getOfferPrice(offer) : null);
}

export function getFiatMax(offer: Offer): number | null {
  return offer.volume_limits?.fiat_max ?? (getBtcMax(offer) != null ? getBtcMax(offer)! * getOfferPrice(offer) : null);
}

export function getFirstSeen(offer: Offer): string | null {
  return offer.status?.first_seen ?? offer.first_seen ?? null;
}

export function getLastSeen(offer: Offer): string | null {
  return offer.status?.last_seen ?? offer.last_seen ?? null;
}

export function isOfferLive(offer: Offer): boolean {
  return offer.status?.is_live ?? offer.is_live ?? false;
}

export function getSellerRatingScore(offer: Offer): number | null {
  const score = offer.seller_rating_score;
  if (score == null || typeof score !== 'number' || !Number.isFinite(score)) {
    return null;
  }
  return score;
}

/** True only for a confirmed-bad score of exactly 0 (banned / wrecked feedback).
 * Unrated, unstaked Bisq 2, RoboSats bond-only, and leftover stake_bonded rows
 * are not hidden. */
export function hasZeroTrustScore(offer: Offer): boolean {
  const confidence = offer.seller_rating_confidence;
  if (
    confidence !== 'account_signing' &&
    confidence !== 'feedback_new' &&
    confidence !== 'feedback_verified'
  ) {
    return false;
  }
  const score = getSellerRatingScore(offer);
  return score === 0;
}

/** Taker-facing security deposit / fidelity bond as a fraction (e.g. 0.03). */
export function getSecurityDepositPct(offer: Offer): number | null {
  const candidates = [
    offer.analysis?.full_volume?.capital?.security_deposit_pct,
    offer.analysis?.capped_volume?.capital?.security_deposit_pct,
    offer.analysis?.min_volume?.capital?.security_deposit_pct,
  ];
  for (const value of candidates) {
    if (typeof value === 'number' && Number.isFinite(value) && value > 0) {
      return value;
    }
  }
  return null;
}

/** Maker's lock as a fraction of trade size. Null when the venue has no stake. */
export function getCounterpartyStakePct(offer: Offer): number | null {
  const value = offer.counterparty_stake_pct;
  if (typeof value === 'number' && Number.isFinite(value) && value > 0) {
    return value;
  }
  return null;
}

// Which precomputed trade-size scenario to read: the offer's full size, the
// operator's fiat-cap size, or the offer's minimum amount. Boolean values are
// accepted for backwards compatibility (true = 'capped', false = 'full').
export type ScenarioKind = 'full' | 'capped' | 'min';
export type ScenarioSelector = ScenarioKind | boolean;

function scenarioKind(sel: ScenarioSelector): ScenarioKind {
  if (sel === true) return 'capped';
  if (sel === false) return 'full';
  return sel;
}

function pickScenario(offer: Offer, sel: ScenarioSelector) {
  switch (scenarioKind(sel)) {
    case 'capped':
      // No trade within the cap reaches the offer's minimum amount.
      if (!isCappedTradeExecutable(offer)) return undefined;
      // The server only builds a capped scenario when the offer is larger than
      // the cap; a smaller offer's capped trade is its full trade.
      return offer.analysis?.capped_volume ?? offer.analysis?.full_volume;
    case 'min':
      return offer.analysis?.min_volume;
    default:
      return offer.analysis?.full_volume;
  }
}

/**
 * The scenario's premium and profit as `tradeMode` prices them. The top-level
 * figures are hedgefull; with no hedge venue enabled they are 0 (no route) and
 * only the hedgeless_double_collateral variant carries the spot-only economics.
 * Offers without a hedgeless variant (ask side) keep the hedgefull figures.
 */
function pickPricing(offer: Offer, sel: ScenarioSelector, tradeMode?: TradeMode) {
  const scenario = pickScenario(offer, sel);
  if (tradeMode === 'hedgeless_double_collateral' && scenario?.hedgeless_double_collateral) {
    return scenario.hedgeless_double_collateral;
  }
  return scenario;
}

export function getNetPremiumPercent(offer: Offer, sel: ScenarioSelector = false, tradeMode?: TradeMode): number | null {
  if (offer.analysis) {
    const pricing = pickPricing(offer, sel, tradeMode);
    return pricing?.premium.net_percent ?? pricing?.premium.avg_net_percent ?? null;
  }
  if (scenarioKind(sel) === 'min') return null;
  return scenarioKind(sel) === 'capped' ? offer.net_premium_percent_capped ?? null : offer.net_premium_percent ?? null;
}

export function getEstimatedProfitBtc(offer: Offer, sel: ScenarioSelector = false, tradeMode?: TradeMode): number | null {
  if (offer.analysis) {
    const pricing = pickPricing(offer, sel, tradeMode);
    return pricing?.profit.btc ?? pricing?.profit.avg_btc ?? null;
  }
  if (scenarioKind(sel) === 'min') return null;
  return scenarioKind(sel) === 'capped' ? offer.estimated_profit_btc_capped ?? null : offer.estimated_profit_btc ?? null;
}

export function getEstimatedProfitFiat(offer: Offer, sel: ScenarioSelector = false, tradeMode?: TradeMode): number | null {
  if (offer.analysis) {
    const pricing = pickPricing(offer, sel, tradeMode);
    return pricing?.profit.fiat ?? pricing?.profit.avg_fiat ?? null;
  }
  if (scenarioKind(sel) === 'min') return null;
  return scenarioKind(sel) === 'capped' ? offer.estimated_profit_fiat_capped ?? null : offer.estimated_profit_fiat ?? null;
}

export function getCappedTradeSizeBtc(offer: Offer): number | null {
  if (offer.analysis?.capped_volume) return offer.analysis.capped_volume.trade_size_btc;
  return offer.cost_breakdown_capped?.btc_amount ?? null;
}

/**
 * False when the offer's minimum amount is above the max fiat limit, so the
 * offer cannot be taken within the cap and has no Net Capped trade.
 */
export function isCappedTradeExecutable(offer: Offer): boolean {
  return offer.analysis?.capped_volume_executable !== false;
}

export function hasCappedScenario(offer: Offer): boolean {
  return !!offer.analysis?.capped_volume || !!offer.cost_breakdown_capped;
}

export type VolumeUnit = 'btc' | 'fiat';

/** Unit a volume denomination ("BTC" or a fiat code) is exact in; null when unrecorded. */
export function volumeUnitOf(denomination: string | null | undefined): VolumeUnit | null {
  const code = denomination?.trim().toUpperCase();
  if (!code) return null;
  return code === 'BTC' ? 'btc' : 'fiat';
}

/** Unit the maker fixed this offer's volume in; null for offers recorded before it was tracked. */
export function getVolumeUnit(offer: Offer): VolumeUnit | null {
  return volumeUnitOf(offer.volume_limits?.volume_denomination);
}

export interface VolumeAmount {
  value: number | null;
  /** Unit the volume is exact in; showing it in the other unit is a price conversion. */
  exactUnit: VolumeUnit | null;
}

/**
 * An offer scenario's trade volume in `unit`. The unit the maker fixed is shown
 * exactly: a fiat-denominated offer's own fiat limit rather than its BTC
 * conversion revalued at the reference price. A capped trade is exact in fiat
 * because the cap is a fiat amount.
 */
export function getOfferVolume(offer: Offer, sel: ScenarioSelector, unit: VolumeUnit): VolumeAmount {
  const kind = scenarioKind(sel);
  const cappedScenario = kind === 'capped' ? offer.analysis?.capped_volume ?? null : null;
  const exactUnit: VolumeUnit | null = cappedScenario ? 'fiat' : getVolumeUnit(offer);
  const btc = getTradeSizeBtc(offer, sel);
  if (unit === 'btc') return { value: btc, exactUnit };
  if (cappedScenario) {
    const cap = cappedScenario.cap_fiat ?? cappedScenario.trade_size_fiat;
    if (cap != null && cap > 0) return { value: cap, exactUnit };
  } else if (exactUnit === 'fiat') {
    const fixed = kind === 'min' ? getFiatMin(offer) : getFiatMax(offer) ?? getFiatMin(offer);
    if (fixed != null && fixed > 0) return { value: fixed, exactUnit };
  }
  const ref = getRefPrice(offer);
  return { value: btc != null && ref != null ? btc * ref : null, exactUnit };
}

export function getMinTradeSizeBtc(offer: Offer): number | null {
  return offer.analysis?.min_volume?.trade_size_btc ?? null;
}

export function hasMinScenario(offer: Offer): boolean {
  return !!offer.analysis?.min_volume;
}

/** Trade size for display/sort: prefer analysis, but never treat 0 as authoritative when volume_limits exist. */
export function getTradeSizeBtc(offer: Offer, sel: ScenarioSelector = false): number | null {
  const scenario = offer.analysis ? pickScenario(offer, sel) : null;
  const fromAnalysis = scenario?.trade_size_btc;
  if (fromAnalysis != null && fromAnalysis > 0) return fromAnalysis;
  if (!offer.analysis) {
    if (scenarioKind(sel) === 'min') return getBtcMin(offer);
    const legacy = scenarioKind(sel) === 'capped' ? offer.cost_breakdown_capped?.btc_amount : offer.cost_breakdown?.btc_amount;
    if (legacy != null && legacy > 0) return legacy;
  }
  return getBtcMax(offer) ?? getBtcMin(offer);
}

export function getDisplayCostBreakdown(offer: Offer, sel: ScenarioSelector = false): CostBreakdown | null {
  if (!offer.analysis) {
    if (scenarioKind(sel) === 'min') return null;
    return scenarioKind(sel) === 'capped' ? offer.cost_breakdown_capped ?? null : offer.cost_breakdown ?? null;
  }

  const scenario = pickScenario(offer, sel);
  if (!scenario) return null;

  const networkFee = offer.btc_network_fee;
  const estimatedProfitPct = scenario.profit.btc != null && scenario.trade_size_btc > 0
    ? (scenario.profit.btc / scenario.trade_size_btc) * 100
    : scenario.profit.avg_btc != null && scenario.trade_size_btc > 0
      ? (scenario.profit.avg_btc / scenario.trade_size_btc) * 100
      : scenario.premium.net_percent ?? scenario.premium.avg_net_percent ?? null;

  const cexTakerBTC = scenario.costs.cex_taker.btc ?? scenario.costs.cex_taker.avg_btc ?? 0;
  const cexTakerPct = scenario.costs.cex_taker.pct ?? scenario.costs.cex_taker.avg_pct ?? (scenario.trade_size_btc > 0 ? (cexTakerBTC / scenario.trade_size_btc) * 100 : 0);
  const withdrawalBTC = scenario.costs.withdrawal.btc ?? scenario.costs.withdrawal.avg_btc ?? 0;
  const withdrawalPct = scenario.costs.withdrawal.pct ?? scenario.costs.withdrawal.avg_pct ?? (scenario.trade_size_btc > 0 ? (withdrawalBTC / scenario.trade_size_btc) * 100 : 0);
  const dexFeeBTC = scenario.costs.dex_fee.btc ?? scenario.costs.dex_fee.avg_btc ?? 0;
  const dexFeePct = scenario.costs.dex_fee.pct ?? scenario.costs.dex_fee.avg_pct ?? (scenario.trade_size_btc > 0 ? (dexFeeBTC / scenario.trade_size_btc) * 100 : 0);
  const networkBTC = networkFee?.btc ?? scenario.costs.network.btc ?? scenario.costs.network.avg_btc ?? 0;
  const networkPct = scenario.costs.network.pct ?? scenario.costs.network.avg_pct ?? (scenario.trade_size_btc > 0 ? (networkBTC / scenario.trade_size_btc) * 100 : 0);
  const totalBTC = scenario.costs.total.btc ?? scenario.costs.total.avg_btc ?? 0;
  const totalPct = scenario.costs.total.pct ?? scenario.costs.total.avg_pct ?? (scenario.trade_size_btc > 0 ? (totalBTC / scenario.trade_size_btc) * 100 : 0);

  // Prefer scenario trade size, but fall back when cost routing left trade_size_btc at 0
  // (non-positive premium / no route) while the offer still has volume_limits.
  const resolvedTradeSize = getTradeSizeBtc(offer, sel) ?? 0;

  return {
    btc_amount: resolvedTradeSize,
    route_cex: scenario.route.cex,
    route_dex: offer.exchange,
    route_method: scenario.route.settlement,
    trade_direction: offer.direction === 'ask' ? 'ask' : 'bid',
    num_network_txs: networkFee?.num_txs ?? networkFee?.detail?.num_txs ?? 0,
    estimated_profit_pct: estimatedProfitPct ?? 0,
    estimated_profit_btc: scenario.profit.btc ?? scenario.profit.avg_btc ?? 0,
    cex_taker_fee_pct: cexTakerPct,
    cex_taker_fee_btc: cexTakerBTC,
    withdrawal_fee_pct: withdrawalPct,
    withdrawal_fee_btc: withdrawalBTC,
    network_fee_pct: networkPct,
    network_fee_btc: networkBTC,
    routing_fee_sum_btc: networkBTC + (scenario.costs?.conversion?.fee_sum_btc ?? 0),
    routing_fee_sum_pct: networkPct + (scenario.costs?.conversion?.fee_sum_pct ?? 0),
    routing_profile: scenario.route.settlement,
    network_fee_method: networkFee?.method ?? scenario.route.settlement,
    network_fee_tier: networkFee?.tier ?? '',
    network_fee_confidence: networkFee?.confidence ?? 0,
    network_fee_detail: networkFee?.detail ?? null,
    conversion: scenario.costs.conversion,
    hedge: scenario.costs.hedge,
    dex_fee_pct: dexFeePct,
    dex_fee_btc: dexFeeBTC,
    total_cost_pct: totalPct,
    total_cost_btc: totalBTC,
    capital: scenario.capital ?? null,
  };
}

export function pastProfitableOrderAsOffer(order: PastProfitableOrder): Offer {
  const raw = order.offer;
  const num = (key: string): number | null => (typeof raw[key] === 'number' ? raw[key] as number : null);
  const str = (key: string): string | null => (typeof raw[key] === 'string' ? raw[key] as string : null);

  return {
    id: order.id,
    exchange: order.exchange,
    direction: order.direction,
    payment_methods: order.payment_methods ?? null,
    offer_id: order.offer_id ?? null,
    status: order.status,
    pricing: order.pricing,
    analysis: order.analysis,
    price: num('price') ?? undefined,
    price_type: str('price_type'),
    first_seen: order.status.first_seen,
    last_seen: order.status.last_seen,
    is_live: order.status.is_live,
    // Prefer the server's whole-life volume limits: for past offers the
    // unfixed side is converted at the average offer price, not the last one.
    volume_limits: order.volume_limits ?? {
      btc_min: num('btc_min'),
      btc_max: num('btc_max'),
      fiat_min: num('fiat_min'),
      fiat_max: num('fiat_max'),
      volume_denomination: str('volume_denomination'),
    },
    seller_rating_score: num('seller_rating_score'),
    seller_rating_confidence: asSellerRatingConfidence(raw.seller_rating_confidence),
    seller_rating_raw: asJsonObject(raw.seller_rating_raw),
    seller_rating_signals: asJsonObject(raw.seller_rating_signals),
    counterparty_stake_btc: num('counterparty_stake_btc'),
    counterparty_stake_pct: num('counterparty_stake_pct'),
  };
}

export function getDisplayAbortCost(offer: Offer, sel: ScenarioSelector = false): AbortCostBreakdown | null {
  if (!offer.analysis) {
    if (scenarioKind(sel) === 'min') return null;
    return scenarioKind(sel) === 'capped' ? offer.abort_cost_capped ?? null : offer.abort_cost ?? null;
  }

  const scenario = pickScenario(offer, sel);
  return scenario?.abort_cost ?? null;
}

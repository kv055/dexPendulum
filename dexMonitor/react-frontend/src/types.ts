import type { ResolvedRoute } from './api/takerControllerContract';

export interface BTCNetworkFeeDetail {
  tx_vbytes: number;
  tx_type: string;
  tx_inputs: number;
  tx_outputs: number;
  num_txs: number;
  selected_sat_vb: number;
  required_confirmations: number;
  selected_inclusion_minutes: number;
  selected_full_confirmation_minutes: number;
  economic_sat_vb: number;
  economic_inclusion_minutes: number;
  economic_full_confirmation_minutes: number;
  standard_sat_vb: number;
  standard_inclusion_minutes: number;
  standard_full_confirmation_minutes: number;
  fast_sat_vb: number;
  fast_inclusion_minutes: number;
  fast_full_confirmation_minutes: number;
  express_sat_vb: number;
  express_inclusion_minutes: number;
  express_full_confirmation_minutes: number;
  congestion_level: string;
  mempool_size_mb: number;
  unconfirmed_tx_count: number;
  data_age_minutes: number;
}

export interface ConversionBreakdown {
  strategy: string;              // "submarine_swap" | "channel_open" | ""
  service_fee_pct: number;
  service_fee_btc: number;
  provider_miner_btc: number;
  lockup_fee_btc: number;
  routing_fee_pct: number;
  routing_fee_btc: number;
  channel_open_btc: number;
  fee_sum_pct: number;
  fee_sum_btc: number;
  crossover_amount_btc: number;
}

export interface CostBreakdown {
  btc_amount: number;
  route_cex: string;
  route_dex: string;
  route_method: string;          // "onchain_direct" | "onchain_hub" | "onchain_swap"
  trade_direction: string;       // "bid" (buy CEX→sell DEX) or "ask" (buy DEX→sell CEX)
  num_network_txs: number;
  estimated_profit_pct: number;
  estimated_profit_btc: number;
  cex_taker_fee_pct: number;
  cex_taker_fee_btc: number;
  withdrawal_fee_pct: number;
  withdrawal_fee_btc: number;
  network_fee_pct: number;
  network_fee_btc: number;
  routing_fee_sum_pct?: number;
  routing_fee_sum_btc?: number;
  routing_profile?: string; // Direct_main2main | Hub_main2main | Swap_main2lightning
  network_fee_method: string;    // "onchain_direct" | "onchain_hub" | "onchain_swap"
  network_fee_tier: string;
  network_fee_confidence: number;
  network_fee_detail: BTCNetworkFeeDetail | null;
  conversion: ConversionBreakdown;
  hedge: HedgeBreakdown;
  dex_fee_pct: number;
  dex_fee_btc: number;
  total_cost_pct: number;
  total_cost_btc: number;
  capital?: CapitalRequirement | null;
}

export type TradeMode = 'hedgefull_single_collateral' | 'hedgeless_double_collateral';

export type TransactionalLiquidityAmountSource = 'custom' | 'capped_volume';
export type TransactionalLiquidityTargetDirection = 'bid' | 'ask';
export type TransactionalLiquiditySource = 'own_channels' | 'lsp_channel';
export type TransactionalRoutingProfile = 'Direct_main2main' | 'Hub_main2main' | 'Swap_main2lightning';

export interface TransactionalLiquiditySettings {
  fiat_currency: string;
  amount_source: TransactionalLiquidityAmountSource;
  amount_fiat: number | null;
  trade_mode: TradeMode;
  target_direction: TransactionalLiquidityTargetDirection;
  lightning_liquidity_source: TransactionalLiquiditySource;
  supported_routing_profiles: TransactionalRoutingProfile[];
  fee_tier: 'economic';
  coupled_hedge: boolean;
  config_version: number;
  updated_at: string;
}

export interface DexPendingLiquidity {
  btc_value: number;
  transaction_count: number;
  statuses: string[];
}

// CapitalRequirement is the capital that must be committed to execute the trade,
// distinct from the fees consumed by it. Broken out into the spot leg (fiat to
// buy BTC on the CEX), the perp hedge collateral, and the DEX security deposit,
// plus the grand total. Fiat figures are 0 when the ref price is unknown.
// Amounts are in the selected fiat currency, not hardcoded to EUR.
// Hedgeless mode adds btc_liquidity_btc (position + deposit) and
// fiat_collateral (position×price only); total_fiat = pool fiat + fiat collateral.
export interface CapitalRequirement {
  btc_amount: number;
  btc_price: number;
  spot_notional: number;
  hedge_collateral: number;
  security_deposit_pct: number;
  security_deposit_side: string;  // "buyer" | "seller" | ""
  security_deposit_btc: number;
  security_deposit_fiat: number;
  total_fiat: number;
  deposit_estimated: boolean;     // true while using the configured %, not the real per-offer value
  trade_mode?: TradeMode | string;
  btc_liquidity_btc?: number;
  fiat_collateral?: number;
}

export interface AbortCostBreakdown {
  btc_amount: number;
  trade_direction: string;
  num_network_txs: number;
  cex_buy_taker: LiveOfferCostComponent;
  cex_sell_taker: LiveOfferCostComponent;
  withdrawal: LiveOfferCostComponent;
  network: LiveOfferCostComponent;
  hedge: HedgeBreakdown;
  total: LiveOfferCostComponent;
}

export interface HedgeBreakdown {
  open_fee_pct: number;
  open_fee_btc: number;
  close_fee_pct: number;
  close_fee_btc: number;
  funding_fee_pct: number;
  funding_fee_btc: number;
  fee_sum_pct: number;
  fee_sum_btc: number;
  side?: 'short' | 'long' | string;
  venue: string;
  instrument: string;
  transfer_minutes: number;
  position?: HedgePositionDetail | null;
}

export interface HedgePositionDetail {
  side?: 'short' | 'long' | string;
  hedge_ratio: number;
  leverage_used: number;
  hedge_notional_eur: number;
  initial_margin_eur: number;
  recommended_collateral: number;
  stress_move_pct: number;
  stress_loss_eur: number;
  maintenance_requirement_eur: number;
  free_collateral_after_stress_eur: number;
  liquidation_move_pct: number;
  btc_price: number;
  // True when this position was reconstructed from persisted per-cycle
  // averages for a closed offer rather than freshly simulated for a live
  // one. Only hedge_ratio, leverage_used, hedge_notional_eur,
  // recommended_collateral, and btc_price are meaningful then — the
  // rest were never persisted and are exactly 0, not real measurements.
  historical?: boolean;
}

export interface LiveOfferStatus {
  is_live: boolean;
  first_seen: string | null;
  last_seen: string | null;
  duration?: {
    hours: number;
    minutes: number;
    display: string;
  } | null;
}

export interface LiveOfferPricing {
  price_type: string | null;
  fiat_currency: string;
  offer_price?: number;
  ref_price?: number | null;
  raw_premium_percent?: number | null;
  avg_offer_price?: number;
  avg_ref_price?: number | null;
  avg_premium_percent?: number | null;
}

export interface LiveOfferVolumeLimits {
  btc_min: number | null;
  btc_max: number | null;
  fiat_min: number | null;
  fiat_max: number | null;
  /** Unit the maker fixed the volume in: "BTC" or the fiat code. The other
   *  pair is a price conversion. Absent for offers recorded before it existed. */
  volume_denomination?: string | null;
}

export interface LiveOfferBTCNetworkFee {
  btc: number;
  method: string;
  tier: string;
  confidence: number;
  num_txs: number;
  required_confirmations: number;
  estimated_arrival_minutes: number;
  detail: BTCNetworkFeeDetail | null;
}

export interface LiveOfferRoute {
  cex: string;
  settlement: string;
}

export interface LiveOfferPremium {
  trade_cost_percent?: number | null;
  net_percent?: number | null;
  avg_trade_cost_percent?: number | null;
  avg_net_percent?: number | null;
}

export interface LiveOfferProfit {
  btc?: number | null;
  fiat?: number | null;
  avg_btc?: number | null;
  avg_fiat?: number | null;
}

export interface LiveOfferCostComponent {
  pct?: number;
  btc?: number;
  avg_pct?: number;
  avg_btc?: number;
}

export interface LiveOfferScenarioCosts {
  cex_taker: LiveOfferCostComponent;
  withdrawal: LiveOfferCostComponent;
  dex_fee: LiveOfferCostComponent;
  network: LiveOfferCostComponent;
  conversion: ConversionBreakdown;
  hedge: HedgeBreakdown;
  total: LiveOfferCostComponent;
}

export interface ManualRouteFeeOption {
  exchange: string;
  fee_pct: number;
  fee_btc: number;
  applicable?: boolean;
  disabled?: boolean;
  disabled_reason?: string;
}

export interface ManualHedgeCostOption {
  exchange: string;
  hedge: HedgeBreakdown;
  disabled: boolean;
  disabled_reason?: string;
}

export interface ManualRouteOptions {
  spot_taker_fees: ManualRouteFeeOption[];
  withdrawal_fees: ManualRouteFeeOption[];
  hedge_costs: ManualHedgeCostOption[];
}

/** Alternate trade-mode economics on the same spot route (hedgeless double collateral). */
export interface LiveOfferModeVariant {
  // Optional for compatibility with live-offer payloads produced before the
  // hedgeless route/network metadata was added. The UI derives fallbacks from
  // the hedgefull breakdown during rolling upgrades.
  route?: LiveOfferRoute;
  num_network_txs?: number;
  network_fee_method?: string;
  premium: LiveOfferPremium;
  profit: LiveOfferProfit;
  costs: LiveOfferScenarioCosts;
  abort_cost?: AbortCostBreakdown | null;
  capital?: CapitalRequirement | null;
}

export interface LiveOfferScenario {
  cap_fiat?: number | null;
  cost_policy?: string | null;
  assumptions?: string[] | null;
  trade_size_btc: number;
  trade_size_fiat: number;
  /** Unit the trade size is exact in ("BTC" or the fiat code); past offers only. */
  volume_denomination?: string | null;
  route: LiveOfferRoute;
  premium: LiveOfferPremium;
  profit: LiveOfferProfit;
  costs: LiveOfferScenarioCosts;
  abort_cost?: AbortCostBreakdown | null;
  capital?: CapitalRequirement | null;
  manual_route_options?: ManualRouteOptions | null;
  hedgeless_double_collateral?: LiveOfferModeVariant | null;
}

export interface LiveOfferAnalysis {
  full_volume: LiveOfferScenario;
  capped_volume?: LiveOfferScenario | null;
  capped_volume_executable?: boolean;
  min_volume?: LiveOfferScenario | null;
}

export interface LifecyclePoint {
  time: string;
  price: number;
  net_premium_pct?: number | null;
}

export type OfferDirection = 'bid' | 'ask';

export interface Offer {
  venue_node_pubkey?: string;
  venue_node_name?: string;
  venue_coordinator_id?: string;
  source_event_id?: string;
  source_event_created_at?: string;
  protocol_version?: number;
  id: number;
  exchange: string;
	direction: OfferDirection;
  price?: number;
  pricing?: LiveOfferPricing;
  raw_premium_percent?: number | null;
  price_diff_percent?: number | null;
  trade_cost_percent?: number | null;
  net_premium_percent?: number | null;
  estimated_profit_btc?: number | null;
  estimated_profit_fiat?: number | null;
  cost_breakdown?: CostBreakdown | null;
  cost_breakdown_capped?: CostBreakdown | null;
  abort_cost?: AbortCostBreakdown | null;
  abort_cost_capped?: AbortCostBreakdown | null;
  trade_cost_percent_capped?: number | null;
  net_premium_percent_capped?: number | null;
  estimated_profit_btc_capped?: number | null;
  estimated_profit_fiat_capped?: number | null;
  volume_limits?: LiveOfferVolumeLimits;
  btc_min?: number | null;
  btc_max?: number | null;
  fiat_min?: number | null;
  fiat_max?: number | null;
  payment_methods: string[] | null;
  offer_id: string | null;
  status?: LiveOfferStatus;
  first_seen?: string | null;
  last_seen?: string | null;
  is_live?: boolean;
  ref_price?: number | null;
  price_type?: string | null;
  btc_network_fee?: LiveOfferBTCNetworkFee | null;
  analysis?: LiveOfferAnalysis | null;
  premium?: number | null;
  time?: string;
  lifecycle?: LifecyclePoint[];
  metadata?: {
    route_resolution?: { status: 'resolved' | 'blocked' | 'out_of_scope'; code?: string; reason?: string };
    resolved_route?: ResolvedRoute;
  } | null;
  // Normalized maker reputation (0-100), null when no signal is obtainable.
  // seller_rating_confidence records which methodology produced it (see
  // internal/sellerrating); seller_rating_raw holds the source inputs.
  seller_rating_score?: number | null;
  seller_rating_confidence?: SellerRatingConfidence | null;
  seller_rating_raw?: Record<string, unknown> | null;
  seller_rating_signals?: Record<string, unknown> | null;
  // Maker's lock as a fraction of trade size (e.g. 0.03). Null when the venue
  // has no counterparty stake.
  counterparty_stake_btc?: number | null;
  counterparty_stake_pct?: number | null;
}

export type SellerRatingConfidence =
  | 'feedback_verified'
  | 'feedback_new'
  | 'stake_bonded'
  | 'reputation_bonded'
  | 'account_signing'
  | 'unavailable';

export interface OHLCCandle {
  time: string;
  open: number;
  high: number;
  low: number;
  close: number;
}

export interface OHLCData {
  candles: OHLCCandle[];
  interval_min?: number;
}

export interface TradingTOTPSecret {
  id: number;
  account_id: number;
  secret: string;
  is_active: boolean;
  created_at: string;
  rotated_at: string | null;
}

export interface TradingPasskey {
  id: number;
  account_id: number;
  credential_id: string;
  rp_id: string;
  private_key_pkcs8: string;
  user_handle: string;
  sign_count: number;
  is_active: boolean;
  created_at: string;
  last_used_at: string | null;
}

export interface TradingSeed {
  id: number;
  account_id: number;
  seed_phrase: string;
  wallet_created_at: string | null;
  created_at: string;
}

export interface TradingAPIKey {
  id: number;
  account_id: number;
  name: string;
  api_key: string;
  api_secret: string | null;
  passphrase: string | null;
  is_active: boolean;
  permissions?: Record<string, string | boolean> | null;
  permissions_checked_at?: string | null;
  permission_check_error?: string | null;
  created_at: string;
  updated_at: string;
}

export interface TradingAccountFileBackup {
  id: number;
  account_id: number;
  file_name: string;
  file_sha256: string;
  file_size_bytes: number;
  modified_at: string | null;
  created_at: string;
}

export interface TradingLNDChannelBackup {
  id: number;
  account_id: number;
  backup_sha256: string;
  backup_size_bytes: number;
  channel_count: number;
  created_at: string;
}

export interface TradingAccount {
  id: number;
  provider: string;
  category: string;
  payment_priority: number;
  is_active: boolean;
  notification_channels: Array<'push' | 'email'> | null;
  email: string | null;
  password: string | null;
  phone: string | null;
  payment_tag: string | null;
  is_healthy: boolean;
  last_health_check: string | null;
  created_at: string;
  updated_at: string;
  totp_secrets: TradingTOTPSecret[];
  passkey_credentials: TradingPasskey[];
  seeds: TradingSeed[];
  api_keys: TradingAPIKey[];
  account_file_backup: TradingAccountFileBackup | null;
  lnd_channel_backup: TradingLNDChannelBackup | null;
  bank_accounts: TradingBankAccount[];
}

export interface TradingAccountCredentialReveal {
  email: string;
  password: string;
  phone: string;
  payment_tag: string;
}

export interface TradingBankAccount {
  id: number;
  account_id: number;
  label: string | null;
  owner_name: string;
  currency: string;
  country: string | null;
  scheme: string;
  details: Record<string, string>;
  is_active: boolean;
  created_at: string;
  updated_at: string;
}

export interface TradingAccountKeyPermissionResult {
  key_id: number;
  name: string;
  permissions: Record<string, string | boolean>;
  error?: string;
}

export interface TradingAccountHealthCheckResult {
  account: TradingAccount;
  status: 'healthy' | 'unhealthy' | 'not_implemented';
  healthy: boolean | null;
  message: string;
  keys?: TradingAccountKeyPermissionResult[];
  checked_at: string;
}

export interface LNDWalletNodeSummary {
  identity_pubkey: string;
  alias: string;
  num_peers: number;
  num_active_channels: number;
  synced_to_chain: boolean;
  synced_to_graph: boolean;
  block_height: number;
}

export interface LNDWalletPeerSummary {
  pub_key: string;
  address: string;
  inbound: boolean;
  sync_type: string;
}

export interface LNDWalletChannelSummary {
  remote_pubkey: string;
  remote_alias: string;
  peer_address: string;
  capacity_sat: number;
  local_balance_sat: number;
  remote_balance_sat: number;
  active: boolean;
  private: boolean;
  health: 'healthy' | 'inactive' | 'low_outbound' | string;
  channel_point: string;
  total_sent_sat: number;
  total_received_sat: number;
}

export interface LNDWalletPendingChannelSummary {
  remote_pubkey: string;
  remote_alias: string;
  capacity_sat: number;
  local_balance_sat: number;
  remote_balance_sat: number;
  state: string;
}

export interface LNDWalletAddressEntry {
  address: string;
  kind: 'lightning' | 'onchain' | string;
  label?: string;
  balance_sat?: number;
  is_internal?: boolean;
  whitelisted_by?: string[];
}

export interface LNDWalletStatus {
  node: LNDWalletNodeSummary;
  peers: LNDWalletPeerSummary[];
  channels: LNDWalletChannelSummary[];
  pending_channels: LNDWalletPendingChannelSummary[];
  addresses: LNDWalletAddressEntry[];
  checked_at: string;
}

export interface LNDWalletState {
  lnd_reachable: boolean;
  lnd_state: string;
  wallet_exists: boolean;
  password_set: boolean;
  client_ready: boolean;
  can_create: boolean;
  last_init_error?: string;
}

export interface ServiceVersions {
  bisq1: string;
  bisq2: string;
  lnd: string;
}

export interface LNDWalletInitResult {
  primary_address: string;
  already_initialized?: boolean;
}

export interface LNDCreateAddressResult {
  address: string;
  label: string;
  kind: string;
  created_at: string;
}

export interface LNDOpenChannelResult {
  funding_txid: string;
  channel_point: string;
  status: 'pending' | string;
}

export interface LNDChannelPreset {
  id: string;
  name: string;
  node_pubkey: string;
  peer_host: string;
  min_funding_amount_sat: number;
  max_funding_amount_sat?: number;
  warning?: string;
  source_url: string;
  verified_at: string;
  enabled: boolean;
}

export interface LNDChannelPresetsResponse {
  presets: LNDChannelPreset[];
}

export interface LNDCloseChannelResult {
  closing_txid: string;
}

export interface LSPChannelConfig { channel_point:string;remote_pubkey:string;provider_label:string;enabled:boolean;headroom_sat:number;max_swap_fee_sat:number;max_swap_fee_ppm:number;updated_at?:string }
export interface LSPChannelStatus extends LSPChannelConfig { configured:boolean;lsp_healthy:boolean;reason?:string;lsp_inbound_sat:number;lsp_outbound_sat:number;usable_inbound_sat:number;usable_outbound_sat:number }
export interface MagmaLSPInfo {
  pool: string;
  public_key: string;
  synced_to_chain: boolean;
  synced_to_graph: boolean;
  block_height: number;
  chain_ready: boolean;
  confirmed_balance_sat?: number;
  unconfirmed_balance_sat?: number;
  outbound_sat?: number;
  wallet_ready?: boolean;
  info: {
    min_required_channel_confirmations: number;
    min_funding_confirms_within_blocks: number;
    max_channel_expiry_blocks: number;
    min_initial_lsp_balance_sat: string;
    max_initial_lsp_balance_sat: string;
    uris?: string[];
  };
}
export interface MagmaOffer {
  id: string;
  side: string;
  status: string;
  base_fee: number;
  fee_rate: number;
  base_fee_cap?: number | null;
  fee_rate_cap?: number | null;
  min_size_sat: number;
  max_size_sat: number;
  total_size_sat: number;
  min_block_length: number;
  seller_score: string;
  seller_pubkey: string;
}
export interface MagmaLSPOrder {
  id: string;
  pool: string;
  order_id: string;
  public_key: string;
  lsp_balance_sat: number;
  announce_channel: boolean;
  channel_expiry_blocks: number;
  order_state: string;
  payment_state: string;
  bolt11_invoice: string;
  order_total_sat: number;
  fee_total_sat: number;
  funding_outpoint: string;
  remote_pubkey: string;
  payment_hash: string;
  auto_registered: boolean;
  failure_reason?: string;
  created_at: string;
  updated_at: string;
}
export interface SubmarineSwapRecord { id:string;trade_id?:number;strategy:'submarine_swap';state:string;lightning_output_sat:number;lockup_amount_sat:number;lockup_txid?:string;invoice_hash?:string;service_fee_sat:number;miner_fee_sat:number;quote_expires_at?:string;created_at:string;updated_at:string }

export interface PastOrderTimeframeStats {
  timeframe: string;
  hours: number;
  premium_order_count: number;
  total_net_profit_btc: number;
  total_net_profit_fiat: number;
  average_order_size_btc: number;
  smallest_order_size_btc: number;
  biggest_order_size_btc: number;
  // present only when max_fiat_limit was set and at least one order exceeded the cap
  total_net_profit_btc_capped?: number | null;
  total_net_profit_fiat_capped?: number | null;
  average_order_size_btc_capped?: number | null;
}

export interface PastOrderStats {
  fiat_currency: string;
  excluded_payment_methods: string[];
  timeframes: PastOrderTimeframeStats[];
}

export interface PastProfitableOrderSummary {
  net_profit_btc: number;
  net_profit_fiat: number;
  trade_size_btc: number;
  trade_size_fiat: number;
  volume_denomination?: string | null;
  net_percent: number;
  cap_fiat?: number | null;
}

export interface PastProfitableOrder {
  id: number;
  exchange: string;
  offer_id?: string | null;
  payment_methods?: string[] | null;
	direction: OfferDirection;
  status: LiveOfferStatus;
  pricing: LiveOfferPricing;
  summary: PastProfitableOrderSummary;
  analysis: LiveOfferAnalysis;
  volume_limits?: LiveOfferVolumeLimits;
  observation_count?: number;
  offer: Record<string, unknown>;
  seller_rating_score?: number | null;
  seller_rating_confidence?: SellerRatingConfidence | null;
  seller_rating_raw?: Record<string, unknown> | null;
  counterparty_stake_pct?: number | null;
}

export interface PastProfitableOrderCompact {
  id: number;
  exchange: string;
  offer_id?: string | null;
  payment_methods?: string[] | null;
	direction: OfferDirection;
  status: LiveOfferStatus;
  pricing: LiveOfferPricing;
  summary: PastProfitableOrderSummary;
  observation_count?: number;
  // Maker reputation/stake as last seen before the offer closed; lifted onto
  // the row (compact and detailed) so the Past trades table can show them.
  seller_rating_score?: number | null;
  seller_rating_confidence?: SellerRatingConfidence | null;
  seller_rating_raw?: Record<string, unknown> | null;
  counterparty_stake_pct?: number | null;
}

export type TakerOpportunityMode = 'net_full' | 'net_capped' | 'net_min';

export interface NamedCount {
  name: string;
  count: number;
}

export interface NamedPremium {
  name: string;
  avg_premium_pct: number;
}

export interface PastPremiumTimeframeStats {
  timeframe: string;
  hours: number;
  avg_premium_by_exchange: NamedPremium[];
  modes?: {
    raw: NamedPremium[];
    net_full: NamedPremium[];
    net_capped: NamedPremium[];
  };
}

export interface PremiumLifetimeStats {
  avg_offer_lifetime_ms: number | null;
  avg_offer_lifetime_ms_by_exchange: { name: string; ms: number }[];
}

export interface PremiumLifetimeModes {
  raw: PremiumLifetimeStats;
  net_full: PremiumLifetimeStats;
  net_capped: PremiumLifetimeStats;
}

// PaymentMethodRow is one payment_methods catalog row as served by
// GET /api/trading/payment_methods (categorization panel + payment-account linking).
export interface PaymentMethodRow {
  id: number;
  name: string;
  merge_regex: string | null;
  alias_list: string[];
  sources: string[];
  currencies: string[];
  category: string;
  account_id: number | null;
  is_active: boolean;
  is_linked: boolean;
  priority: number;
  match_order: number;
  popularity: number;
  link_label: string | null;
  created_at: string;
  updated_at: string;
}

// BisqPaymentAccount is one payment account saved in the bisq1 daemon's own profile, as
// served by GET /api/taker-controller/bisq/payment-accounts.
export interface BisqPaymentAccount {
  id: string;
  account_name: string;
  payment_method_id: string;
  trade_currency: string;
}

export interface BisqPaymentMethod {
  id: string;
  max_trade_period: number;
  max_trade_limit: number;
}

export interface BisqPaymentAccountForm {
  payment_method_id: string;
  fields: Record<string, string>;
  supported: boolean;
  unsupported_reason?: string;
}

// Generic callers submit the camelCase fields from the fresh Bisq form. The legacy SEPA
// properties remain optional so older callers retain their existing request shape.
export interface BisqCreatePaymentAccountPayload {
  payment_method_id?: string;
  payment_method_type?: string;
  fields?: Record<string, string>;
  account_name?: string;
  holder_name?: string;
  iban?: string;
  bic?: string;
  country_code?: string;
}

// --- Bisq1 daemon wallet (proxied via GET /api/taker-controller/bisq/wallet/*) ---

export interface BisqBTCBalance {
  available_sats: number;
  reserved_sats: number;
  total_available_sats: number;
  locked_sats: number;
}

export interface BisqBSQBalance {
  available_confirmed_sats: number;
  unverified_sats: number;
  unconfirmed_change_sats: number;
  locked_for_voting_sats: number;
  lockup_bonds_sats: number;
  unlocking_bonds_sats: number;
}

export interface BisqWalletBalances {
  btc?: BisqBTCBalance | null;
  bsq?: BisqBSQBalance | null;
}

export interface BisqWalletAddress {
  address: string;
  balance_sats: number;
  num_confirmations: number;
  is_address_unused: boolean;
}

export interface BisqWalletTransaction {
  tx_id: string;
  input_sum_sats: number;
  output_sum_sats: number;
  fee_sats: number;
  size_bytes: number;
  is_pending: boolean;
  memo?: string;
}

export interface PaymentMethodUpdatePayload {
  merge_regex: string | null;
  alias_list: string[];
  sources: string[];
  currencies: string[];
  category: string;
  account_id: number | null;
  priority: number;
}

// PaymentMethodChatTemplate is one chat request template for a payment method / DEX pair.
export interface PaymentMethodChatTemplate {
  id: number;
  exchange: string;
  trade_direction: 'bid' | 'ask';
  payment_method_id: number;
  template: string;
  is_active: boolean;
  created_at: string;
  updated_at: string;
}

// TradingWalletAddress is a wallet_addresses row (CEX/hop deposit addresses).
export interface TradingWalletAddress {
  id: number;
  label: string;
  address: string;
}

// Live premium summary for currently-live offers (best/avg ask & bid premium
// pct). Mirrors the Go pastorders.GeneralStatsPremiumSummary struct.
export interface GeneralStatsPremiumSummaryData {
  best_ask_premium_pct: number | null;
  avg_ask_premium_pct: number | null;
  best_bid_premium_pct: number | null;
  avg_bid_premium_pct: number | null;
}

// One offer in the lifecycle/premium, volume/premium, and counterparty-deposit
// bubble charts. Live lifecycles run from first_seen to now; past lifecycles
// run from first_seen to last_seen. Volume is the offered BTC size used as an
// axis or bubble area. CounterpartyStakeBTC/Pct are the maker's lock; omit/null
// when the venue has none (those offers are dropped from the matching deposit
// chart).
export interface OfferLifecyclePremiumPoint {
  lifecycle_hours: number;
  premium_rate_pct: number;
  volume_btc: number;
  counterparty_stake_btc?: number | null;
  counterparty_stake_pct?: number | null;
  exchange: string;
  direction: OfferDirection;
  is_live: boolean;
}

// Statistics for the live dimension: currently-live offers only.
export interface LiveStatisticsData {
  total_offers: number;
  active_offers: number;
  exchanges_live: number;
  offers_by_exchange: NamedCount[];
  payment_method_counts: NamedCount[];
  premium_summary: GeneralStatsPremiumSummaryData;
  offer_lifecycle_points: OfferLifecyclePremiumPoint[];
}

// Statistics for the past dimension: closed offers only.
export interface PastStatisticsData {
  total_offers: number;
  offers_by_exchange: NamedCount[];
  payment_method_counts: NamedCount[];
  past_premiums: PastPremiumTimeframeStats[];
  premium_lifetimes: PremiumLifetimeModes;
  offer_lifecycle_points: OfferLifecyclePremiumPoint[];
}

// Statistics that span both live and past offers in the configured window.
export interface SharedStatisticsData {
  hours: number;
  total_offers: number;
  active_offers: number;
  exchanges_live: number;
  offers_by_exchange: NamedCount[];
  payment_method_counts: NamedCount[];
}

// Response shape of POST /api/statistics.
export interface StatisticsResponse {
  live: LiveStatisticsData;
  past: PastStatisticsData;
  shared: SharedStatisticsData;
}

export interface PaymentMethodGroup {
  name: string;
  display_name: string;
  methods: string[];
}

export interface CexInfo {
  name: string;
}

export interface DexRoutingProfile {
  dex: string;
  bid: string;
  ask: string;
}

export interface FeeTierOption {
  value: string;
  label: string;
}

export interface TradeCostConfig {
  cexes: CexInfo[];
  dex_routing_profiles: DexRoutingProfile[];
  fee_tiers: FeeTierOption[];
}

export type PremiumFilterMode = 'raw' | 'net_full' | 'net_capped';
export type LiveRangeMetric = 'profit' | 'premium';
export type PaymentMethodScope = 'all' | 'linked';

export interface Filters {
  direction: string;
  exchange: string;
  excludedExchanges: string[];
  payment: string;
  /** Whether offers must include a catalog method linked to one of our accounts. */
  paymentScope: PaymentMethodScope;
  /** Canonical linked method names selected for a finer-grained payment filter. */
  selectedLinkedPaymentMethods: string[];
  status: string;
  premiumOnly: boolean;
  premiumMin: string;
  premiumMax: string;
  profitMin: string;
  profitMax: string;
  /** Which live-offer range is active. The inactive range must not filter. */
  rangeMetric: LiveRangeMetric;
  premiumMode: PremiumFilterMode;
  hours: string;
  cex: string;
  fiat: string;
}

export interface CexAssetBalance {
  asset: string;
  available: number;
  total: number;
  usd_value?: number;
}

export interface CexBalancesResponse {
  bitcoin?: CexAssetBalance | null;
  fiat: CexAssetBalance[];
  /** Complete non-zero spot-wallet inventory. Kept separate from the legacy BTC/fiat summaries. */
  assets?: CexAssetBalance[];
  source: string;
}

export interface CexHedgePosition {
  transaction_id: number;
  status: string;
  direction: string;
  venue?: string;
  instrument?: string;
  size_btc?: number;
  fee?: number;
  opened_at?: string;
  closed_at?: string;
  open_details?: unknown;
  close_details?: unknown;
}

export interface CexHedgePositionsResponse {
  active: CexHedgePosition[];
  past: CexHedgePosition[];
}

// CEX list item types and MM execution transport contracts are generated from
// the shared OpenAPI schemas. Keep UI-only models handwritten here.
export type {
  CexDepositAddress,
  CexHedgeOpenResult,
  CexPreTradeCheckRequest,
  CexSpotBuyResult,
  CexSpotTrade,
  CexTradeflowRequest,
  CexTradeflowResult,
  CexWithdrawalAddress,
  ExecutionDetail,
  FeeLine,
  MempoolTxStatus,
  MMTransactionStatus,
  PreTradeCheckReport,
  PreTradeCheckResult,
  ResolvedRoute,
  WithdrawalTrackResult,
} from './api/takerControllerContract';

// HedgePositionUpdate is one live snapshot of a perpetual hedge position, normalized
// server-side from each futures venue's native feed. Prices/PnL/margin are in
// `currency` (the venue's quote currency, typically USD/USDT).
export interface HedgePositionUpdate {
  venue: string;              // kraken_futures | binance_futures | coinbase_futures
  instrument: string;         // PI_XBTUSD | BTCUSDT | BTC-PERP
  side: string;               // long | short | flat
  size_btc: number;
  entry_price: number;
  mark_price: number;
  liquidation_price?: number;
  unrealized_pnl: number;
  margin: number;
  funding_rate?: number;
  currency: string;
  updated_at: string;         // RFC3339
  connected: boolean;         // upstream feed health
  error?: string;             // last upstream error, if any
}

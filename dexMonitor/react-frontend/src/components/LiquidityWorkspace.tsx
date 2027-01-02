import { useEffect, useMemo, useState, type FormEvent, type ReactNode } from 'react';
import { zodResolver } from '@hookform/resolvers/zod';
import * as Tabs from '@radix-ui/react-tabs';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useForm, useWatch, type FieldErrors, type UseFormRegisterReturn } from 'react-hook-form';
import { z } from '../shared/zod';
import { errorMessage } from '../api/client';
import { perform, type Report } from '../shared/actionReport';
import { cexDepositAddressesQuery, lndChannelPresetsQuery, lndWalletQuery, tradingAccountsQuery } from '../shared/queries';
import { useAction, useLatest } from '../shared/queryClient';
import { useConfirm } from '../shared/useConfirm';
import { PaymentNotificationsSetting } from './PaymentNotificationsSetting';
import { closeLNDChannel, createMagmaLSPOrder, fetchCexBalances, fetchCexHedgePositions, fetchDexPendingLiquidity, fetchLSPChannel, fetchLSPChannelStatus, fetchMagmaLSPInfo, fetchMagmaLSPOrder, fetchMagmaOffers, fetchSubmarineSwaps, fetchTransactionalLiquiditySettings, openLNDChannel, payMagmaLSPOrder, updateLSPChannel, updateTransactionalLiquiditySettings } from '../utils/api';
import type { CexAssetBalance, CexHedgePosition, LNDChannelPreset, LNDWalletChannelSummary, LSPChannelConfig, LSPChannelStatus, MagmaLSPOrder, MagmaOffer, TradeMode, TradingAccount, TransactionalLiquidityAmountSource, TransactionalLiquiditySettings, TransactionalLiquiditySource, TransactionalLiquidityTargetDirection, TransactionalRoutingProfile } from '../types';
import { useFilters } from '../hooks/useFilters';
import { usePreferences } from '../hooks/usePreferences';
import { useCEXPermissions } from '../hooks/useCEXPermissions';
import { LocalQrCode } from './LocalQrCode';

type PoolAction = 'fill' | 'drain';
type TransferRoute = 'exchange' | 'manual';

type CexLiquiditySource = {
  accountID: number;
  provider: string;
  spotAssets: CexAssetBalance[];
  activeHedges: CexHedgePosition[];
  error?: string;
};

function TargetCell({ value, unavailable = false }: { value?: string; unavailable?: boolean }) {
  if (unavailable) return <span className="lw-card__value is-muted">Not required</span>;
  if (!value) return <span className="lw-card__value is-muted">Not configured</span>;
  return <span className="lw-card__value">{value}</span>;
}

function LiquidityTargetIndicator({ atOrAbove }: { atOrAbove: boolean }) {
  return <span className={`lw-status ${atOrAbove ? 'is-at-target' : 'is-below-target'}`}>
    {atOrAbove ? 'Liquidity at or above target' : 'Liquidity below target'}
  </span>;
}

function ChevronIcon({ open }: { open: boolean }) {
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" className={`lw-chevron${open ? ' is-open' : ''}`}>
      <path d="M4 6l4 4 4-4" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

type LiquidityCardTone = 'cex' | 'lnd' | 'lightning' | 'dex';
type ExpandableCard = 'cex' | 'hub' | 'lightning';

type Coverage = { ratio: number; label: string };

/** How much of the target is covered, or null when either side is unknown. A zero target needs no inventory. */
function coverageRatio(current: number | null, target: number | null): Coverage | null {
  if (current == null || target == null) return null;
  if (target <= 0) return { ratio: 1, label: 'No minimum required' };
  const ratio = Math.max(0, current / target);
  return { ratio, label: `${Math.round(ratio * 100)}% of target` };
}

function LiquidityCard({
  tone,
  marker,
  title,
  subtitle,
  currentLabel,
  current,
  target,
  coverage,
  atTarget,
  controls,
  expand,
  compact,
  children,
}: {
  tone: LiquidityCardTone;
  marker: string;
  title: string;
  subtitle: string;
  currentLabel: string;
  current: ReactNode;
  target: ReactNode;
  coverage: Coverage | null;
  atTarget: boolean;
  controls?: ReactNode;
  expand?: { expanded: boolean; onToggle: () => void; label: string; controls: string };
  compact: boolean;
  children?: ReactNode;
}) {
  const expanded = expand?.expanded ?? false;
  const currentContent = <><span className="lw-label">{currentLabel}</span>{current}</>;
  return (
    <div role="listitem" className={`lw-card lw-card--${tone}${expanded ? ' is-expanded' : ''}${compact ? ' is-compact' : ''}`}>
      <div className="lw-card__header">
        <span className="lw-card__marker" aria-hidden="true">{marker}</span>
        <div className="lw-card__titles">
          <div className="lw-card__title">{title}</div>
          <div className="lw-card__subtitle">{subtitle}</div>
        </div>
        <div className="lw-card__controls">
          {controls}
          {expand && (
            <button type="button" className="lw-icon-button" aria-label={`${expanded ? 'Collapse' : 'Expand'} ${expand.label}`} aria-expanded={expanded} aria-controls={expand.controls} onClick={expand.onToggle}>
              <ChevronIcon open={expanded} />
            </button>
          )}
        </div>
      </div>
      <div className="lw-card__figures">
        {expand
          ? <button type="button" className="lw-card__current" aria-expanded={expanded} aria-controls={expand.controls} onClick={expand.onToggle}>{currentContent}</button>
          : <div className="lw-card__current">{currentContent}</div>}
        <div className="lw-card__target"><span className="lw-label">Target</span>{target}</div>
      </div>
      <div className="lw-card__footer">
        <div className="lw-card__footer-row">
          <LiquidityTargetIndicator atOrAbove={atTarget} />
          {coverage && <span className="lw-card__coverage">{coverage.label}</span>}
        </div>
        <div className={`lw-meter ${atTarget ? 'is-at-target' : 'is-below-target'}`} aria-hidden="true">
          <span style={{ width: `${Math.min(100, (coverage?.ratio ?? 0) * 100)}%` }} />
        </div>
      </div>
      {expanded && children}
    </div>
  );
}

const FIAT_OPTIONS = ['EUR', 'USD', 'GBP', 'AUD', 'CHF', 'SEK', 'NOK', 'CAD'];
const TRADE_MODE_OPTIONS: Array<{ value: TradeMode; label: string }> = [
  { value: 'hedgefull_single_collateral', label: 'Hedgefull' },
  { value: 'hedgeless_double_collateral', label: 'Hedgeless' },
];

const ROUTING_PROFILE_OPTIONS: Array<{ value: TransactionalRoutingProfile; label: string }> = [
  { value: 'Direct_main2main', label: 'Direct' },
  { value: 'Hub_main2main', label: 'Hub' },
  { value: 'Swap_main2lightning', label: 'Swap' },
];

const HEDGEFULL_ROUTING_MATRIX_PROFILES: Record<TransactionalRoutingProfile, { route: string; requirement: string }> = {
  Direct_main2main: { route: 'CEX → DEX wallet/contract', requirement: 'Direct mainnet settlement' },
  Hub_main2main: { route: 'CEX → Mainnet Hub → DEX wallet/contract', requirement: 'Mainnet hub reserve available' },
  Swap_main2lightning: { route: 'CEX → Lightning → DEX wallet/contract', requirement: 'Lightning routing reserve available' },
};

const HEDGELESS_ROUTING_MATRIX_PROFILES: Partial<Record<TransactionalRoutingProfile, { route: string; requirement: string }>> = {
  Hub_main2main: { route: 'Pool → DEX wallet/contract → Pool refill', requirement: 'Mainnet hub reserve available' },
  Swap_main2lightning: { route: 'Pool Lightning swap → DEX wallet/contract → Pool refill', requirement: 'Lightning routing reserve available' },
};

const DEFAULT_ROUTING_PROFILES: TransactionalRoutingProfile[] = ROUTING_PROFILE_OPTIONS.map(option => option.value);

function routingProfileOptions(tradeMode: TradeMode) {
  return tradeMode === 'hedgeless_double_collateral'
    ? ROUTING_PROFILE_OPTIONS.filter(option => option.value !== 'Direct_main2main')
    : ROUTING_PROFILE_OPTIONS;
}

function normalizeSupportedRoutingProfiles(profiles: string[] | null | undefined, tradeMode: TradeMode): TransactionalRoutingProfile[] {
  const availableProfiles = routingProfileOptions(tradeMode).map(option => option.value);
  const selected = availableProfiles.filter(profile => (profiles ?? []).includes(profile));
  return selected.length > 0 ? selected : availableProfiles;
}

function routingMatrixDetails(profile: TransactionalRoutingProfile, tradeMode: TradeMode): { route: string; requirement: string } {
  return tradeMode === 'hedgeless_double_collateral'
    ? HEDGELESS_ROUTING_MATRIX_PROFILES[profile] ?? HEDGEFULL_ROUTING_MATRIX_PROFILES[profile]
    : HEDGEFULL_ROUTING_MATRIX_PROFILES[profile];
}

function swapRoutingEnabled(profiles: readonly string[]) {
  return profiles.includes('Swap_main2lightning');
}

function formatRoutingProfiles(profiles: readonly string[]) {
  return ROUTING_PROFILE_OPTIONS.filter(option => profiles.includes(option.value)).map(option => option.label).join(' · ');
}

function SegmentedControl({ label, field, value, options }: {
  label: string;
  field: UseFormRegisterReturn;
  value: string;
  options: ReadonlyArray<{ value: string; label: string }>;
}) {
  return (
    <div className="lt-segmented" role="radiogroup" aria-label={label}>
      {options.map(option => (
        <label key={option.value} className={option.value === value ? 'is-selected' : ''}>
          <input type="radio" className="sr-only" value={option.value} {...field} />
          {option.label}
        </label>
      ))}
    </div>
  );
}

const TARGET_DIRECTION_OPTIONS: Array<{ value: TransactionalLiquidityTargetDirection; label: string }> = [
  { value: 'bid', label: 'Bid' },
  { value: 'ask', label: 'Ask' },
];
const AMOUNT_SOURCE_OPTIONS: Array<{ value: TransactionalLiquidityAmountSource; label: string }> = [
  { value: 'custom', label: 'Custom' },
  { value: 'capped_volume', label: 'Max position' },
];
const LIGHTNING_SOURCE_OPTIONS: Array<{ value: TransactionalLiquiditySource; label: string }> = [
  { value: 'own_channels', label: 'Own collateral' },
  { value: 'lsp_channel', label: 'LSP collateral' },
];

const CEX_INVENTORY_PANES = [
  { id: 'balances', label: 'Balances', soon: '' },
  { id: 'positions', label: 'Open positions', soon: 'Open spot and futures positions for this exchange will appear here.' },
  { id: 'trades', label: 'Trade history', soon: 'Spot and futures fills for this exchange will appear here.' },
  { id: 'withdrawals', label: 'Withdraw history', soon: 'Withdrawal history for this exchange will appear here.' },
];

function CexInventoryComingSoon({ detail }: { detail: string }) {
  return (
    <div className="liquidity-cex-inventory__soon">
      <strong>Coming soon</strong>
      <p>{detail}</p>
    </div>
  );
}

const emptyLSPConfig: LSPChannelConfig = {
  channel_point: '',
  remote_pubkey: '',
  provider_label: '',
  enabled: false,
  headroom_sat: 0,
  max_swap_fee_sat: 0,
  max_swap_fee_ppm: 0,
};

const DEFAULT_MAGMA_EXPIRY_BLOCKS = 4320;

function formatFiatValue(value: number, currency: string) {
  return `${value.toLocaleString(undefined, { maximumFractionDigits: 2 })} ${currency}`;
}

function shortAddress(address: string) {
  return address.length <= 22 ? address : `${address.slice(0, 12)}…${address.slice(-8)}`;
}

function bitcoinAddressExplorerUrl(address: string) {
  return `https://mempool.space/address/${encodeURIComponent(address)}`;
}

function CopyIcon() {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className="liquidity-hub-inventory__icon">
      <rect x="8.5" y="8.5" width="11" height="11" rx="1.5" fill="none" stroke="currentColor" strokeWidth="1.7" />
      <path d="M7.5 15.5h-1a2 2 0 0 1-2-2v-9a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1" fill="none" stroke="currentColor" strokeWidth="1.7" />
    </svg>
  );
}

function ExternalLinkIcon() {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true" className="liquidity-hub-inventory__icon">
      <path d="M14 5h5v5" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" />
      <path d="M10 14 19 5" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" />
      <path d="M19 14v5H5V5h5" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

function HubAddressCopyButton({ address }: { address: string }) {
  const [copied, setCopied] = useState(false);

  const copyAddress = async () => {
    try {
      await navigator.clipboard.writeText(address);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1400);
    } catch {
      setCopied(false);
    }
  };

  return (
    <button
      type="button"
      className="liquidity-hub-inventory__action"
      aria-label={copied ? 'Address copied' : 'Copy address'}
      title={copied ? 'Copied' : 'Copy address'}
      onClick={() => void copyAddress()}
    >
      {copied ? '✓' : <CopyIcon />}
    </button>
  );
}

function HubInventoryAddress({
  label,
  address,
  balanceSat,
  balanceUnit,
  whitelistedBy,
}: {
  label: string;
  address: string;
  balanceSat: number;
  balanceUnit: HubBalanceUnit;
  whitelistedBy?: string[];
}) {
  return (
    <div className="liquidity-hub-inventory__address">
      <div className="liquidity-hub-inventory__address-row">
        <div className="liquidity-hub-inventory__address-main">
          <strong title={label}>{label}</strong>
          <code>{address}</code>
        </div>
        <div className="liquidity-hub-inventory__address-actions">
          <HubAddressCopyButton address={address} />
          <a
            href={bitcoinAddressExplorerUrl(address)}
            target="_blank"
            rel="noreferrer"
            className="liquidity-hub-inventory__action"
            aria-label="View address on mempool.space"
            title="View on mempool.space"
          >
            <ExternalLinkIcon />
          </a>
        </div>
        <span className="liquidity-hub-inventory__address-balance mono-nums">{formatHubBalance(balanceSat, balanceUnit)}</span>
      </div>
      {whitelistedBy && whitelistedBy.length > 0 && (
        <div className="liquidity-hub-inventory__whitelist">
          <span>Whitelisted on</span>
          {whitelistedBy.map(provider => (
            <span className="liquidity-hub-inventory__pill" key={provider}>{provider}</span>
          ))}
        </div>
      )}
    </div>
  );
}

function formatSats(value: number) {
  return `${new Intl.NumberFormat().format(value)} sats`;
}

function formatBTC(value: number) {
  return `${value.toLocaleString(undefined, { minimumFractionDigits: 0, maximumFractionDigits: 8 })} BTC`;
}

type HubBalanceUnit = 'btc' | 'sats';

const HUB_BALANCE_UNIT_STORAGE_KEY = 'dex-hub-balance-unit';

function formatHubBalance(balanceSat: number, unit: HubBalanceUnit) {
  return unit === 'sats' ? formatSats(balanceSat) : formatBTC(balanceSat / 1e8);
}

function HubBalanceUnitToggle({ unit, onChange }: { unit: HubBalanceUnit; onChange: (unit: HubBalanceUnit) => void }) {
  return (
    <div className="liquidity-hub-unit-toggle" role="group" aria-label="Balance unit">
      <button type="button" aria-pressed={unit === 'btc'} className={unit === 'btc' ? 'is-selected' : ''} onClick={() => onChange('btc')}>BTC</button>
      <button type="button" aria-pressed={unit === 'sats'} className={unit === 'sats' ? 'is-selected' : ''} onClick={() => onChange('sats')}>sats</button>
    </div>
  );
}

function LightningSplit({ outboundSat, inboundSat }: { outboundSat: number; inboundSat: number }) {
  const total = outboundSat + inboundSat;
  const outboundPct = total > 0 ? Math.max(4, (outboundSat / total) * 100) : 50;
  return (
    <div className="lightning-split">
      <div className="lightning-split__bar" aria-hidden="true"><span style={{ width: `${outboundPct}%` }} /></div>
      <div className="lightning-split__legend"><span>Outbound {formatSats(outboundSat)}</span><span>Inbound {formatSats(inboundSat)}</span></div>
    </div>
  );
}

function LightningChannelRow({
  channel,
  closing,
  onClose,
  onForceClose,
}: {
  channel: LNDWalletChannelSummary;
  closing: boolean;
  onClose: () => void;
  onForceClose: () => void;
}) {
  return (
    <article className="lightning-channel">
      <header>
        <div>
          <strong>{channel.remote_alias || shortAddress(channel.remote_pubkey)}</strong>
          <span>{channel.active ? 'Active' : 'Inactive'}{channel.private ? ' · Private' : ''}</span>
        </div>
        <code title={channel.channel_point}>{shortAddress(channel.channel_point)}</code>
      </header>
      <LightningSplit outboundSat={channel.local_balance_sat} inboundSat={channel.remote_balance_sat} />
      <dl>
        <div><dt>Capacity</dt><dd>{formatSats(channel.capacity_sat)}</dd></div>
        <div><dt>Outbound</dt><dd>{formatSats(channel.local_balance_sat)}</dd></div>
        <div><dt>Inbound</dt><dd>{formatSats(channel.remote_balance_sat)}</dd></div>
      </dl>
      <div className="lightning-channel__actions">
        <button type="button" disabled={closing} onClick={onClose}>{closing ? 'Closing…' : 'Close'}</button>
        <button type="button" disabled={closing} onClick={onForceClose}>Force close</button>
      </div>
    </article>
  );
}

function formatAssetAmount(value: number) {
  return value.toLocaleString(undefined, { maximumFractionDigits: 8 });
}

const LIQUIDITY_POLL_MS = 60_000;
const MAGMA_ORDER_POLL_MS = 5_000;
const MAGMA_FINAL_STATES = ['COMPLETED', 'FAILED'];
const TRANSACTIONAL_SETTINGS_KEY = ['transactional-liquidity-settings'];
const LSP_CONFIG_KEY = ['lsp-channel'];
const LSP_STATUS_KEY = ['lsp-channel-status'];
const NO_ACCOUNTS: TradingAccount[] = [];
const NO_CEX_LIQUIDITY: CexLiquiditySource[] = [];

type TransactionalForm = Omit<TransactionalLiquiditySettings, 'amount_fiat' | 'config_version' | 'updated_at'> & { amount_fiat: string };

const DEFAULT_TRANSACTIONAL_FORM: TransactionalForm = {
  fiat_currency: 'EUR',
  amount_source: 'custom',
  amount_fiat: '',
  trade_mode: 'hedgefull_single_collateral',
  target_direction: 'bid',
  lightning_liquidity_source: 'own_channels',
  supported_routing_profiles: DEFAULT_ROUTING_PROFILES,
  fee_tier: 'economic',
  coupled_hedge: false,
};

function transactionalFormFrom(settings: TransactionalLiquiditySettings): TransactionalForm {
  return {
    fiat_currency: settings.fiat_currency,
    amount_source: settings.amount_source,
    amount_fiat: settings.amount_fiat == null ? '' : String(settings.amount_fiat),
    trade_mode: settings.trade_mode,
    target_direction: settings.target_direction ?? 'bid',
    lightning_liquidity_source: settings.lightning_liquidity_source ?? 'own_channels',
    supported_routing_profiles: normalizeSupportedRoutingProfiles(settings.supported_routing_profiles, settings.trade_mode),
    fee_tier: settings.fee_tier ?? 'economic',
    coupled_hedge: settings.coupled_hedge ?? false,
  };
}

const isPositive = (value: number) => Number.isFinite(value) && value > 0;
const firstError = (errors: FieldErrors) => String(Object.values(errors)[0]?.message);

/** The request for a target. Capped volume saves the current position limit from Settings. */
const targetSchema = (maxFiatLimit: number | null) => z.custom<TransactionalForm>().transform((form, context) => {
  const cappedVolume = form.amount_source === 'capped_volume';
  const amount = Number(cappedVolume ? maxFiatLimit : form.amount_fiat);
  if (!isPositive(amount)) {
    context.addIssue({
      code: 'custom',
      path: ['amount_fiat'],
      message: cappedVolume
        ? 'Set a positive Max Position Size (Fiat) in Settings before saving capped volume.'
        : 'Enter a persisted fiat amount greater than zero.',
    });
    return z.NEVER;
  }
  return {
    ...form,
    amount_fiat: amount,
    supported_routing_profiles: normalizeSupportedRoutingProfiles(form.supported_routing_profiles, form.trade_mode),
    coupled_hedge: form.trade_mode === 'hedgefull_single_collateral' && form.coupled_hedge,
  };
});

// New server data keeps unsaved edits. Cancel and a finished save drop them, and
// must say so: an explicit reset() applies the form's resetOptions as well.
const KEEP_EDITS = { keepDirtyValues: true };
const DROP_EDITS = { keepDirtyValues: false };

const EMPTY_CHANNEL_FORM = { presetID: '', nodePubkey: '', peerHost: '', fundingSats: '', pushSats: '', feeRate: '2', private: false };

const openChannelSchema = (presets: LNDChannelPreset[]) => z.object({
  presetID: z.string(),
  nodePubkey: z.string().trim(),
  peerHost: z.string().trim(),
  fundingSats: z.string(),
  pushSats: z.string(),
  feeRate: z.string(),
  private: z.boolean(),
}).transform((form, context) => {
  const preset = presets.find(({ id }) => id === form.presetID);
  const fundingSats = Number(form.fundingSats);
  const pushSats = Number(form.pushSats || 0);
  const feeRate = Number(form.feeRate || 2);
  if ((!preset && !form.nodePubkey) || !isPositive(fundingSats) || !(pushSats >= 0 && pushSats < fundingSats) || !isPositive(feeRate)) {
    context.addIssue({ code: 'custom', path: ['fundingSats'], message: 'Enter a node pubkey or choose a public node, then provide valid funding, push, and fee amounts.' });
    return z.NEVER;
  }
  return { ...form, preset, fundingSats, pushSats, feeRate };
});

const magmaOrderSchema = z.object({
  pool: z.string(),
  inboundSats: z.string(),
  expiryBlocks: z.string(),
  privateChannel: z.boolean(),
}).transform(({ pool, inboundSats, expiryBlocks, privateChannel }, context) => {
  const order = { pool, lsp_balance_sat: Number(inboundSats), announce_channel: !privateChannel, channel_expiry_blocks: Number(expiryBlocks) };
  if (!isPositive(order.lsp_balance_sat)) context.addIssue({ code: 'custom', path: ['inboundSats'], message: 'Enter a positive inbound capacity in sats.' });
  if (!isPositive(order.channel_expiry_blocks)) context.addIssue({ code: 'custom', path: ['expiryBlocks'], message: 'Enter a positive channel expiry in blocks.' });
  return order;
});

function lspConfigFrom(status: LSPChannelStatus): LSPChannelConfig {
  const { channel_point, remote_pubkey, provider_label, enabled, headroom_sat, max_swap_fee_sat, max_swap_fee_ppm, updated_at } = status;
  return { channel_point, remote_pubkey, provider_label, enabled, headroom_sat, max_swap_fee_sat, max_swap_fee_ppm, updated_at };
}

/** Balances and hedges per exchange. A failing exchange keeps its last known inventory and carries the error. */
async function loadCexLiquidity(accounts: TradingAccount[], previous: CexLiquiditySource[] = []): Promise<CexLiquiditySource[]> {
  return Promise.all(accounts.map(async ({ id: accountID, provider }) => {
    const [balances, hedges] = await Promise.allSettled([fetchCexBalances(accountID), fetchCexHedgePositions(accountID)]);
    const failed = [balances, hedges].filter(result => result.status === 'rejected');
    const error = failed.length === 2 ? errorMessage(failed[0].reason, 'Source unavailable') : 'Partial source unavailable';
    const prior = failed.length > 0 && previous.find(source => source.accountID === accountID);
    if (prior) return { ...prior, error };
    const response = balances.status === 'fulfilled' ? balances.value : null;
    return {
      accountID,
      provider,
      spotAssets: response?.assets ?? [response?.bitcoin, ...(response?.fiat ?? [])].filter((balance): balance is CexAssetBalance => Boolean(balance)),
      activeHedges: hedges.status === 'fulfilled' ? hedges.value.active : [],
      error: failed.length > 0 ? error : undefined,
    };
  }));
}

export function LiquidityWorkspace() {
  const queryClient = useQueryClient();
  const refreshLndWallet = () => queryClient.invalidateQueries({ queryKey: lndWalletQuery.queryKey });
  const { filters, refPrice } = useFilters();
  const { maxFiatLimit } = usePreferences();
  const { exchanges: cexPolicies, ready: cexPoliciesReady } = useCEXPermissions();
  const [action, setAction] = useState<PoolAction>('fill');
  const [poolExpanded, setPoolExpanded] = useState(true);
  const [openChannelFormExpanded, setOpenChannelFormExpanded] = useState(false);
  const [expandedCard, setExpandedCard] = useState<ExpandableCard | null>(null);
  const toggleCard = (card: ExpandableCard) => setExpandedCard(current => (current === card ? null : card));
  const cexInventoryExpanded = expandedCard === 'cex';
  const hubInventoryExpanded = expandedCard === 'hub';
  const lightningInventoryExpanded = expandedCard === 'lightning';
  const [hubBalanceUnit, setHubBalanceUnit] = useState<HubBalanceUnit>(() => {
    const stored = window.localStorage.getItem(HUB_BALANCE_UNIT_STORAGE_KEY);
    return stored === 'sats' ? 'sats' : 'btc';
  });
  const [transferRoute, setTransferRoute] = useState<TransferRoute>('exchange');
  const [amount, setAmount] = useState('');
  const [manualAddress, setManualAddress] = useState('');
  const [selectedCexInventoryAccountID, setSelectedCexInventoryAccountID] = useState<number | null>(null);
  const { confirm, confirmDialog } = useConfirm();
  const [cexInventoryPane, setCexInventoryPane] = useState('balances');
  // The operator's picks. The effective exchange and destination are derived
  // below from the options that exist (selectedExchangeID, selectedDestination).
  const [exchangeChoice, setSelectedExchangeID] = useState('');
  const [destinationChoice, setSelectedDestination] = useState('');
  const [feedback, setFeedback] = useState<string | null>(null);
  const [channelReport, setChannelReport] = useState<Report>({});
  // Null until an action reports; a load error shows only until then.
  const [lspReport, setLspReport] = useState<Report | null>(null);
  const [createdMagmaOrder, setCreatedMagmaOrder] = useState<MagmaLSPOrder | null>(null);
  const [magmaNotice, setMagmaNotice] = useState<string | null>(null);
  const [transactionalEditing, setTransactionalEditing] = useState(false);
  const [transactionalReport, setTransactionalReport] = useState<Report>({});
  const saveTarget = useAction();
  const saveRoute = useAction();
  const openChannel = useAction();
  const closeChannel = useAction();
  const saveLsp = useAction();
  const createOrder = useAction();
  const payOrder = useAction();

  const accountsQuery = useQuery({ ...tradingAccountsQuery, refetchInterval: LIQUIDITY_POLL_MS });
  const accounts = accountsQuery.data ?? NO_ACCOUNTS;
  // Balances cover all active CEX accounts. The exchange selector is separately
  // restricted by the authoritative capability policy below.
  const activeCexAccounts = accounts.filter(account => account.category === 'CEX' && account.is_active && account.api_keys.some(key => key.is_active));
  const cexQuery = useQuery({
    queryKey: ['cex-liquidity', activeCexAccounts.map(account => account.id)],
    queryFn: ({ client, queryKey }) => loadCexLiquidity(activeCexAccounts, client.getQueryData(queryKey)),
    enabled: accountsQuery.data !== undefined,
    refetchInterval: LIQUIDITY_POLL_MS,
  });
  const cexLiquidity = useLatest(cexQuery.data) ?? NO_CEX_LIQUIDITY;
  const lndQuery = useQuery({ ...lndWalletQuery, refetchInterval: LIQUIDITY_POLL_MS });
  const lndWallet = lndQuery.data ?? null;
  const dexQuery = useQuery({
    queryKey: ['dex-pending-liquidity'],
    queryFn: () => fetchDexPendingLiquidity(),
    refetchInterval: LIQUIDITY_POLL_MS,
  });
  const dexPendingLiquidity = dexQuery.data ?? null;
  const loadingAccounts = accountsQuery.isFetching;
  const liquidityLoading = accountsQuery.isFetching || cexQuery.isFetching || lndQuery.isFetching || dexQuery.isFetching;
  const cexLiquidityError = accountsQuery.error;
  const lndLiquidityError = lndQuery.error;

  const settingsQuery = useQuery({ queryKey: TRANSACTIONAL_SETTINGS_KEY, queryFn: () => fetchTransactionalLiquiditySettings() });
  const transactionalSettings = settingsQuery.data ?? null;
  const transactionalLoading = settingsQuery.isPending;
  const targetForm = useForm({
    defaultValues: DEFAULT_TRANSACTIONAL_FORM,
    values: transactionalSettings ? transactionalFormFrom(transactionalSettings) : undefined,
    resetOptions: KEEP_EDITS,
    resolver: zodResolver(targetSchema(maxFiatLimit)),
  });
  const target = useWatch({ control: targetForm.control }) as TransactionalForm;
  const transactionalError = transactionalReport.error ?? (settingsQuery.error && errorMessage(settingsQuery.error));
  // The operator's pick, or the source that trades use.
  const [lightningPathChoice, setLightningPath] = useState<TransactionalLiquiditySource | null>(null);
  const lightningPath = lightningPathChoice ?? transactionalSettings?.lightning_liquidity_source ?? 'own_channels';
  const lspPaneOpen = lightningPath === 'lsp_channel';

  const channelPresets = useQuery(lndChannelPresetsQuery).data ?? [];
  const channelForm = useForm({ defaultValues: EMPTY_CHANNEL_FORM, resolver: zodResolver(openChannelSchema(channelPresets)) });
  const selectedChannelPresetID = useWatch({ control: channelForm.control, name: 'presetID' });
  const lspConfigQuery = useQuery({ queryKey: LSP_CONFIG_KEY, queryFn: () => fetchLSPChannel() });
  const lspStatusQuery = useQuery({ queryKey: LSP_STATUS_KEY, queryFn: () => fetchLSPChannelStatus() });
  const swapsQuery = useQuery({ queryKey: ['submarine-swaps'], queryFn: async () => (await fetchSubmarineSwaps()) ?? [] });
  const lspStatus = lspStatusQuery.data ?? null;
  const lspForm = useForm<LSPChannelConfig>({
    defaultValues: emptyLSPConfig,
    values: lspStatus?.configured ? lspConfigFrom(lspStatus) : lspConfigQuery.data,
    resetOptions: KEEP_EDITS,
  });
  const lspConfig = useWatch({ control: lspForm.control }) as LSPChannelConfig;
  const lspLoadError = lspConfigQuery.error ?? lspStatusQuery.error ?? swapsQuery.error;
  const lspError = lspReport ? lspReport.error : lspLoadError && errorMessage(lspLoadError);

  const magmaForm = useForm({
    defaultValues: { pool: 'recommended', inboundSats: '', expiryBlocks: String(DEFAULT_MAGMA_EXPIRY_BLOCKS), privateChannel: true },
    resolver: zodResolver(magmaOrderSchema),
  });
  const { getValues: getMagmaValues, setValue: setMagmaValue } = magmaForm;
  const magmaPool = useWatch({ control: magmaForm.control, name: 'pool' });
  const magmaInfoQuery = useQuery({
    queryKey: ['magma-info', magmaPool],
    queryFn: () => fetchMagmaLSPInfo(magmaPool),
    enabled: lspPaneOpen,
  });
  const magmaInfo = useLatest(magmaInfoQuery.data) ?? null;
  const magmaInfoLoading = lspPaneOpen && magmaInfoQuery.isPending;
  // Fill empty order fields from the quote.
  useEffect(() => {
    if (!magmaInfo) return;
    const { inboundSats, expiryBlocks } = getMagmaValues();
    const minInbound = Number(magmaInfo.info?.min_initial_lsp_balance_sat || 0);
    if (!inboundSats && minInbound > 0) setMagmaValue('inboundSats', String(minInbound));
    if (!expiryBlocks) setMagmaValue('expiryBlocks', String(Math.min(DEFAULT_MAGMA_EXPIRY_BLOCKS, magmaInfo.info?.max_channel_expiry_blocks || DEFAULT_MAGMA_EXPIRY_BLOCKS)));
  }, [magmaInfo, getMagmaValues, setMagmaValue]);
  const magmaOffersQuery = useQuery({ queryKey: ['magma-offers'], queryFn: () => fetchMagmaOffers(), enabled: lspPaneOpen });
  const magmaOffers = magmaOffersQuery.data ?? [];
  const magmaOffersLoading = magmaOffersQuery.isFetching;

  const magmaOrderKey = ['magma-order', createdMagmaOrder?.id];
  const magmaOrder = useQuery({
    queryKey: magmaOrderKey,
    queryFn: async ({ signal }) => {
      const next = await fetchMagmaLSPOrder(createdMagmaOrder!.id);
      if (!next?.id) throw new Error('Magma returned no order.');
      if (signal.aborted) return next;
      if (next.order_state === 'COMPLETED') {
        setMagmaNotice(next.auto_registered ? 'Magma channel opened and registered as the LSP channel.' : 'Magma channel opened.');
        void queryClient.invalidateQueries({ queryKey: LSP_STATUS_KEY });
        void refreshLndWallet();
      }
      if (next.order_state === 'FAILED') setMagmaNotice(next.failure_reason || 'Magma order failed.');
      return next;
    },
    initialData: createdMagmaOrder ?? undefined,
    // A failed poll does not stop the polling; a final state does.
    enabled: query => query.state.data?.order_state != null && !MAGMA_FINAL_STATES.includes(query.state.data.order_state),
    refetchInterval: MAGMA_ORDER_POLL_MS,
  }).data;

  // The CEX policy table is authoritative: an effective spot capability means
  // the account has verified spot-trading and withdrawal permissions and the
  // operator has enabled it. Account-health alone is intentionally not used.
  const connectedExchanges = useMemo(() => {
    if (!cexPoliciesReady) return [];
    const eligibleAccountIDs = new Set(
      cexPolicies
        .filter(policy => policy.execution_supported && policy.spot.effective_enabled)
        .map(policy => policy.account_id),
    );
    return accounts.filter(account => account.category === 'CEX' && eligibleAccountIDs.has(account.id));
  }, [accounts, cexPolicies, cexPoliciesReady]);
  const lndAddresses = useMemo(() => lndWallet?.addresses.filter(address => address.kind === 'onchain') ?? [], [lndWallet]);
  // Keep the pick while that exchange is connected, else fall back to the first.
  const selectedExchangeID = connectedExchanges.some(account => String(account.id) === exchangeChoice)
    ? exchangeChoice
    : (connectedExchanges[0] ? String(connectedExchanges[0].id) : '');
  const selectedExchange = connectedExchanges.find(account => String(account.id) === selectedExchangeID) ?? null;
  // A drain to an exchange needs that exchange's BTC deposit addresses.
  const needsDepositAddresses = action !== 'fill' && transferRoute !== 'manual' && selectedExchangeID !== '';
  const depositQuery = useQuery({ ...cexDepositAddressesQuery(Number(selectedExchangeID)), enabled: needsDepositAddresses });
  const depositAddresses = needsDepositAddresses ? (depositQuery.data ?? []).filter(address => address.asset.trim().toUpperCase() === 'BTC') : [];
  const loadingDestination = needsDepositAddresses && depositQuery.isPending;
  const loadError = accountsQuery.error ?? (needsDepositAddresses ? depositQuery.error : null);
  const channels = lndWallet?.channels ?? [];
  const pendingChannels = lndWallet?.pending_channels ?? [];
  const selectedChannelPreset = channelPresets.find(preset => preset.id === selectedChannelPresetID);
  const lndOnChainSats = lndAddresses.reduce((sum, address) => sum + (address.balance_sat ?? 0), 0);
  const lspChannelPoint = lspStatus?.configured ? lspStatus.channel_point : lspConfig.channel_point;
  const lspLiquidityChannel = channels.find(channel => channel.channel_point === lspChannelPoint);
  const ownLiquidityChannels = channels.filter(channel => channel.channel_point !== lspChannelPoint);
  const ownCapacitySats = ownLiquidityChannels.reduce((sum, channel) => sum + channel.capacity_sat, 0);
  const ownOutboundSats = ownLiquidityChannels.reduce((sum, channel) => sum + channel.local_balance_sat, 0);
  const ownInboundSats = ownLiquidityChannels.reduce((sum, channel) => sum + channel.remote_balance_sat, 0);
  const lightningRoutingSource = transactionalSettings?.lightning_liquidity_source ?? 'own_channels';
  const routingCapacitySats = lightningRoutingSource === 'lsp_channel'
    ? (lspLiquidityChannel?.capacity_sat ?? 0)
    : ownCapacitySats;
  const incompleteSwaps = (swapsQuery.data ?? []).filter(item => !['settled', 'refunded'].includes(item.state));
  const magmaChainReady = magmaInfo?.chain_ready ?? lndWallet?.node?.synced_to_chain ?? false;
  const magmaBlockHeight = magmaInfo?.block_height ?? lndWallet?.node?.block_height;
  const lightningOutboundSat = channels.filter(channel => channel.active).reduce((sum, channel) => sum + (channel.local_balance_sat || 0), 0);
  const magmaOutboundSat = magmaInfo?.outbound_sat ?? lightningOutboundSat;
  const magmaConfirmedSat = magmaInfo?.confirmed_balance_sat ?? lndOnChainSats;
  const magmaWalletReady = magmaInfo != null ? magmaInfo.wallet_ready !== false && magmaOutboundSat > 0 : magmaOutboundSat > 0;
  const magmaCanCreate = magmaChainReady && magmaWalletReady;
  const totalCexFiatValue = useMemo(() => cexLiquidity.reduce((sum, source) => sum + source.spotAssets.reduce((assetSum, balance) => {
    if (balance.asset === filters.fiat) return assetSum + balance.available;
    if (balance.asset === 'BTC' && refPrice != null) return assetSum + balance.available * refPrice;
    return assetSum;
  }, 0), 0), [cexLiquidity, filters.fiat, refPrice]);
  const selectedCexInventory = cexLiquidity.find(source => source.accountID === selectedCexInventoryAccountID) ?? cexLiquidity[0] ?? null;
  const destinationOptions = action === 'fill'
    ? lndAddresses.map(address => ({ address: address.address, label: address.label || 'LND on-chain address', network: 'Bitcoin' }))
    : depositAddresses.map(address => ({ address: address.address, label: 'CEX BTC deposit address', network: address.network || 'Bitcoin' }));
  // Keep the picked address while it is offered, else the first one. A manual
  // drain types its own address and has no selected destination.
  const selectedDestination = action !== 'fill' && transferRoute === 'manual'
    ? ''
    : (destinationOptions.some(option => option.address === destinationChoice) ? destinationChoice : (destinationOptions[0]?.address ?? ''));
  const sourceLabel = action === 'fill'
    ? (transferRoute === 'exchange' ? `${selectedExchange?.provider ?? 'Selected exchange'} BTC wallet` : 'External BTC wallet')
    : 'LND on-chain wallet';
  const destinationLabel = action === 'fill'
    ? 'LND on-chain wallet'
    : (transferRoute === 'exchange' ? `${selectedExchange?.provider ?? 'Selected exchange'} BTC wallet` : 'External BTC address');

  const transactionalAmount = transactionalSettings?.amount_fiat ?? null;
  const btcTarget = transactionalAmount != null && refPrice != null && transactionalSettings?.fiat_currency === filters.fiat && refPrice > 0
    ? transactionalAmount / refPrice
    : null;
  const targetFiat = transactionalSettings && transactionalAmount != null
    ? formatFiatValue(transactionalAmount, transactionalSettings.fiat_currency)
    : undefined;
  const targetBTC = btcTarget != null ? formatBTC(btcTarget) : undefined;
  const lndTargetBTC = transactionalSettings?.trade_mode === 'hedgefull_single_collateral' ? formatBTC(0) : targetBTC;
  const routingProfiles = transactionalSettings
    ? normalizeSupportedRoutingProfiles(transactionalSettings.supported_routing_profiles, transactionalSettings.trade_mode)
    : [];
  // Matches the four target cards: CEX fiat, Mainnet Hub BTC, Lightning BTC,
  // and DEX wallet BTC (currently zero).
  const requiredFiat = transactionalAmount;
  const requiredBitcoin = transactionalSettings?.trade_mode === 'hedgeless_double_collateral'
    ? btcTarget == null ? null : btcTarget * 2
    : 0;
  const requiredCapital = requiredFiat != null && requiredBitcoin != null && refPrice != null && transactionalSettings?.fiat_currency === filters.fiat
    ? requiredFiat + requiredBitcoin * refPrice
    : null;
  const hubRequiredBitcoin = transactionalSettings?.trade_mode === 'hedgeless_double_collateral' ? btcTarget : 0;
  const swapRequiredBitcoin = transactionalSettings?.trade_mode === 'hedgeless_double_collateral' ? btcTarget : 0;
  const selectedRoutingOutboundSat = lightningRoutingSource === 'lsp_channel'
    ? (lspLiquidityChannel?.local_balance_sat ?? 0)
    : ownOutboundSats;
  const hasFreshCexInventory = !liquidityLoading && !cexLiquidityError && cexLiquidity.length > 0;
  const hasFreshLndInventory = !liquidityLoading && !lndLiquidityError && lndWallet != null;
  const cexAtTarget = transactionalAmount != null && hasFreshCexInventory && totalCexFiatValue >= transactionalAmount;
  const hubAtTarget = transactionalSettings != null && hubRequiredBitcoin != null && hasFreshLndInventory && lndOnChainSats / 1e8 >= hubRequiredBitcoin;
  const lightningAtTarget = transactionalSettings != null && swapRequiredBitcoin != null && hasFreshLndInventory && selectedRoutingOutboundSat / 1e8 >= swapRequiredBitcoin;
  const dexAtTarget = !liquidityLoading && !dexQuery.error && dexPendingLiquidity != null && dexPendingLiquidity.btc_value >= 0;
  const routingProfileStatus: Record<TransactionalRoutingProfile, { ready: boolean; detail: string }> = {
    Direct_main2main: {
      ready: requiredCapital != null && hasFreshCexInventory && totalCexFiatValue >= requiredCapital,
      detail: requiredCapital == null
        ? 'Waiting for matching CEX price'
        : !hasFreshCexInventory
          ? 'CEX inventory unavailable'
          : `${formatFiatValue(totalCexFiatValue, transactionalSettings?.fiat_currency ?? filters.fiat)} available`,
    },
    Hub_main2main: {
      ready: hasFreshLndInventory && hubRequiredBitcoin != null && lndOnChainSats / 1e8 >= hubRequiredBitcoin,
      detail: hubRequiredBitcoin == null
        ? 'Waiting for matching CEX price'
        : !hasFreshLndInventory
          ? 'Mainnet Hub inventory unavailable'
          : `${formatBTC(lndOnChainSats / 1e8)} available`,
    },
    Swap_main2lightning: {
      ready: hasFreshLndInventory && swapRequiredBitcoin != null && selectedRoutingOutboundSat / 1e8 >= swapRequiredBitcoin,
      detail: swapRequiredBitcoin == null
        ? 'Waiting for matching CEX price'
        : !hasFreshLndInventory
          ? 'Lightning inventory unavailable'
          : `${formatBTC(selectedRoutingOutboundSat / 1e8)} available`,
    },
  };

  useEffect(() => {
    window.localStorage.setItem(HUB_BALANCE_UNIT_STORAGE_KEY, hubBalanceUnit);
  }, [hubBalanceUnit]);

  const saveTransactionalSettings = targetForm.handleSubmit(settings => perform(saveTarget, setTransactionalReport, async () => {
    const updated = await updateTransactionalLiquiditySettings(settings);
    queryClient.setQueryData(TRANSACTIONAL_SETTINGS_KEY, updated);
    targetForm.reset(transactionalFormFrom(updated), DROP_EDITS);
    setLightningPath(null);
    setTransactionalEditing(false);
    return 'Transactional liquidity targets saved.';
  }), errors => setTransactionalReport({ error: firstError(errors) }));

  const persistLightningRoutingSource = (source: TransactionalLiquiditySource) => {
    const amountFiat = transactionalSettings?.amount_fiat;
    if (!transactionalSettings || amountFiat == null || amountFiat <= 0) {
      setChannelReport({ error: 'Save a transactional liquidity target before choosing which Lightning path trades should use.' });
      return;
    }
    perform(saveRoute, setChannelReport, async () => {
      const updated = await updateTransactionalLiquiditySettings({
        ...transactionalFormFrom(transactionalSettings),
        amount_fiat: amountFiat,
        lightning_liquidity_source: source,
      });
      queryClient.setQueryData(TRANSACTIONAL_SETTINGS_KEY, updated);
      targetForm.setValue('lightning_liquidity_source', source, { shouldDirty: true });
      setLightningPath(source);
      return source === 'lsp_channel'
        ? 'Trades will route through the registered LSP channel.'
        : 'Trades will route through your own Lightning channels.';
    });
  };

  const cancelTransactionalEditing = () => {
    targetForm.reset(undefined, DROP_EDITS);
    setTransactionalEditing(false);
    setTransactionalReport({});
  };

  const followTradeMode = () => {
    const { trade_mode, supported_routing_profiles } = targetForm.getValues();
    if (trade_mode !== 'hedgefull_single_collateral') targetForm.setValue('coupled_hedge', false, { shouldDirty: true });
    targetForm.setValue('supported_routing_profiles', normalizeSupportedRoutingProfiles(supported_routing_profiles, trade_mode), { shouldDirty: true });
  };

  const toggleRoutingProfile = (profile: TransactionalRoutingProfile) => {
    const { supported_routing_profiles: current, trade_mode } = target;
    const next = current.includes(profile)
      ? current.filter(item => item !== profile)
      : normalizeSupportedRoutingProfiles([...current, profile], trade_mode);
    if (next.length > 0) targetForm.setValue('supported_routing_profiles', next, { shouldDirty: true });
  };

  const transactionalNotice = transactionalReport.notice;
  useEffect(() => {
    if (!transactionalNotice) return;
    const timeout = window.setTimeout(() => setTransactionalReport({}), 5000);
    return () => window.clearTimeout(timeout);
  }, [transactionalNotice]);

  const selectAction = (next: PoolAction) => {
    setAction(next);
    setFeedback(null);
  };

  const selectRoute = (next: TransferRoute) => {
    setTransferRoute(next);
    setFeedback(null);
  };

  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const numericAmount = Number(amount);
    if (!Number.isFinite(numericAmount) || numericAmount <= 0) {
      setFeedback('Enter an amount greater than zero.');
      return;
    }
    const destination = transferRoute === 'manual' && action === 'drain' ? manualAddress.trim() : selectedDestination;
    const source = transferRoute === 'manual' && action === 'fill' ? manualAddress.trim() : 'connected exchange';
    if ((transferRoute === 'exchange' && !selectedExchange) || !destination || !source) {
      setFeedback('Choose a connected exchange and a destination address before creating a transfer request.');
      return;
    }
    setFeedback('A dedicated wallet-transfer API is not connected yet. No transfer was sent.');
  };

  const saveLspChannel = (config: LSPChannelConfig, notice: string) => perform(saveLsp, setLspReport, async () => {
    const saved = await updateLSPChannel(config);
    queryClient.setQueryData(LSP_CONFIG_KEY, saved);
    lspForm.reset(saved, DROP_EDITS);
    await queryClient.invalidateQueries({ queryKey: LSP_STATUS_KEY });
    return notice;
  });

  const selectLspCandidate = (channelPoint: string) => {
    const channel = channels.find(item => item.channel_point === channelPoint);
    lspForm.setValue('channel_point', channel?.channel_point || '', { shouldDirty: true });
    lspForm.setValue('remote_pubkey', channel?.remote_pubkey || '', { shouldDirty: true });
    lspForm.setValue('provider_label', channel?.remote_alias || lspConfig.provider_label, { shouldDirty: true });
    lspForm.setValue('enabled', Boolean(channel), { shouldDirty: true });
  };

  // Magma errors share the line below the registration form with the LSP errors.
  const reportMagma = ({ error, notice }: Report) => {
    setLspReport(current => ({ notice: current?.notice, error }));
    setMagmaNotice(notice ?? null);
  };

  const createMagmaOrder = magmaForm.handleSubmit(order => {
    if (!magmaChainReady) {
      reportMagma({ error: 'LND must finish syncing to chain before creating a Magma order.' });
      return;
    }
    if (!magmaWalletReady) {
      reportMagma({ error: `LND Lightning outbound is too low to pay a Magma invoice (outbound ${formatSats(magmaOutboundSat)}, confirmed wallet ${formatSats(magmaConfirmedSat)}).` });
      return;
    }
    perform(createOrder, reportMagma, async () => {
      setCreatedMagmaOrder(await createMagmaLSPOrder(order));
      return 'Magma order created. Pay the invoice from LND or copy it for manual payment.';
    });
  }, errors => reportMagma({ error: firstError(errors) }));

  const payMagmaOrderFromLnd = () => {
    if (!magmaOrder) return;
    if (!magmaWalletReady || magmaOutboundSat < (magmaOrder.order_total_sat || 0)) {
      reportMagma({ error: `LND Lightning outbound is too low to pay this Magma invoice (outbound ${formatSats(magmaOutboundSat)}, invoice ${formatSats(magmaOrder.order_total_sat || 0)}).` });
      return;
    }
    perform(payOrder, reportMagma, async () => {
      queryClient.setQueryData(magmaOrderKey, await payMagmaLSPOrder(magmaOrder.id));
      return 'Invoice payment submitted from LND. Waiting for Magma to open the channel.';
    });
  };

  const copyMagmaInvoice = async () => {
    if (!magmaOrder?.bolt11_invoice) return;
    try {
      await navigator.clipboard.writeText(magmaOrder.bolt11_invoice);
      setMagmaNotice('Invoice copied to clipboard.');
    } catch {
      setLspReport({ error: 'Could not copy the invoice to the clipboard.' });
    }
  };

  const applyMagmaOffer = (offer: MagmaOffer) => {
    const maxExpiry = Number(magmaInfo?.info?.max_channel_expiry_blocks || 0);
    const { inboundSats, expiryBlocks: current } = getMagmaValues();
    const requested = Number(inboundSats);
    const maxSize = Math.max(offer.max_size_sat, offer.min_size_sat);
    const inbound = Math.min(Math.max(isPositive(requested) ? requested : offer.min_size_sat, offer.min_size_sat), maxSize);
    const minExpiry = Math.max(offer.min_block_length || 1, 1);
    let expiryBlocks = isPositive(Number(current)) ? Math.max(Number(current), minExpiry) : minExpiry;
    if (maxExpiry > 0) expiryBlocks = Math.min(expiryBlocks, maxExpiry);
    setMagmaValue('inboundSats', String(inbound));
    setMagmaValue('expiryBlocks', String(expiryBlocks));
    reportMagma({ notice: `Prefilled from offer ${shortAddress(offer.id)}: inbound clamped to ${formatSats(offer.min_size_sat)}–${formatSats(offer.max_size_sat)}, expiry at least ${offer.min_block_length} blocks. Magma matches orders automatically; the closer the conditions the likelier this seller is picked.` });
  };

  const submitOpenChannel = channelForm.handleSubmit(async ({ preset, nodePubkey, peerHost, fundingSats, pushSats, feeRate, private: isPrivate }) => {
    const hasExistingChannel = !!preset && [...channels, ...pendingChannels]
      .some(({ remote_pubkey }) => remote_pubkey.toLowerCase() === preset.node_pubkey.toLowerCase());
    const confirmation = [
      `Open a channel with ${preset?.name ?? nodePubkey}?`,
      `Local funding: ${formatSats(fundingSats)}`,
      `Push amount: ${formatSats(pushSats)}`,
      `Fee: ${feeRate} sat/vB · ${isPrivate ? 'Private' : 'Public'} channel`,
      'The channel will remain pending until its funding transaction confirms.',
      hasExistingChannel ? 'An open or pending channel already exists for this peer.' : '',
    ].filter(Boolean).join('\n');
    if (!await confirm(confirmation)) return;

    perform(openChannel, setChannelReport, async () => {
      const result = await openLNDChannel({
        preset_id: preset?.id,
        node_pubkey: preset ? undefined : nodePubkey,
        peer_host: preset ? undefined : peerHost || undefined,
        local_funding_amount_sat: fundingSats,
        push_sat: pushSats,
        sat_per_vbyte: feeRate,
        private: isPrivate,
        allow_additional_channel: hasExistingChannel,
      });
      channelForm.reset();
      await refreshLndWallet();
      return `Channel opening submitted and is pending confirmation. Funding transaction: ${result.funding_txid || 'pending'}.`;
    });
  }, errors => setChannelReport({ error: firstError(errors) }));

  const submitCloseChannel = async (channelPoint: string, force: boolean) => {
    const message = force ? 'Force-close this channel? This can be slower and more expensive.' : 'Cooperatively close this channel?';
    if (!await confirm(message)) return;

    perform(closeChannel, setChannelReport, async () => {
      const result = await closeLNDChannel({ channel_point: channelPoint, force, sat_per_vbyte: 2 });
      await refreshLndWallet();
      return `Channel close submitted. Closing transaction: ${result.closing_txid || 'pending'}.`;
    }, channelPoint);
  };

  const lspPaneError = lspError || channelReport.error;
  const lspPaneMessage = lspPaneError || lspReport?.notice || channelReport.notice;
  // While the target form is open, the cards shrink to a row of tiles so the form fits without scrolling.
  const boardCondensed = expandedCard == null && !transactionalLoading && (transactionalEditing || !transactionalSettings);

  return (
    <div className={`liquidity-workspace${expandedCard ? ' has-expanded-card' : ''}`}>
      {confirmDialog}
      <section aria-label="Liquidity allocation" className="liquidity-overview">
        <div className={`lw-board${expandedCard ? ' has-expanded' : boardCondensed ? ' is-condensed' : ''}`} role="list" aria-label="Liquidity state">
          <LiquidityCard
            tone="cex"
            marker="01"
            title="CEX Spot & Hedge"
            subtitle="Exchange inventory"
            currentLabel="Current inventory"
            current={liquidityLoading && cexLiquidity.length === 0 ? <span className="lw-card__value is-muted">Loading…</span> : cexLiquidityError && cexLiquidity.length === 0 ? <span className="lw-card__value is-error">Unavailable</span> : cexLiquidity.length === 0 ? <span className="lw-card__value is-muted">No connected CEX</span> : <strong className="lw-card__value">{formatFiatValue(totalCexFiatValue, filters.fiat)}</strong>}
            target={<TargetCell value={targetFiat} />}
            coverage={hasFreshCexInventory ? coverageRatio(totalCexFiatValue, transactionalAmount) : null}
            atTarget={cexAtTarget}
            expand={{ expanded: cexInventoryExpanded, onToggle: () => toggleCard('cex'), label: 'CEX inventory', controls: 'cex-inventory-details' }}
            compact={boardCondensed || (expandedCard != null && !cexInventoryExpanded)}
          >
            {cexInventoryExpanded && <div id="cex-inventory-details" className="liquidity-cex-inventory lw-card__body" aria-label="CEX inventory details">
              {cexLiquidity.length > 0 && selectedCexInventory
                ? <Tabs.Root className="liquidity-cex-inventory__exchange" value={cexInventoryPane} onValueChange={setCexInventoryPane}>
                  <div className="liquidity-cex-inventory__exchange-header">
                    <label>
                      <span>Exchange</span>
                      <select aria-label="CEX inventory exchange" value={selectedCexInventory.accountID} onChange={event => setSelectedCexInventoryAccountID(Number(event.target.value))}>
                        {cexLiquidity.map(source => {
                          const duplicateName = cexLiquidity.filter(item => item.provider === source.provider).length > 1;
                          return <option key={source.accountID} value={source.accountID}>{duplicateName ? `${source.provider} · ${source.accountID}` : source.provider}</option>;
                        })}
                      </select>
                    </label>
                    <span>{selectedCexInventory.error ? selectedCexInventory.error : 'Connected'}</span>
                  </div>
                  <Tabs.List className="liquidity-cex-inventory__tabs" aria-label="CEX inventory sections">
                    {CEX_INVENTORY_PANES.map(pane => <Tabs.Trigger key={pane.id} value={pane.id}>{pane.label}</Tabs.Trigger>)}
                  </Tabs.List>
                  <Tabs.Content value="balances">
                    {(() => {
                      const selectedPolicy = cexPolicies.find(item =>
                        item.account_id === selectedCexInventory.accountID ||
                        item.exchange.trim().toLowerCase() === selectedCexInventory.provider.trim().toLowerCase(),
                      );
                      const activeInstrument = selectedPolicy?.active_hedge_instrument;
                      const isDefaultInstrument = !selectedPolicy?.policy?.hedge_instrument || selectedPolicy.policy.hedge_instrument === selectedPolicy.default_hedge_instrument;
                      return (
                        <>
                          <div className="liquidity-cex-inventory__location"><div className="liquidity-cex-inventory__location-title"><span>Spot</span><small>{selectedCexInventory.spotAssets.length} asset{selectedCexInventory.spotAssets.length === 1 ? '' : 's'}</small></div>{selectedCexInventory.spotAssets.length > 0 ? <div className="liquidity-cex-inventory__assets">{selectedCexInventory.spotAssets.map(balance => <div key={`${balance.asset}-${balance.total}`}><span>{balance.asset}</span><span className="mono-nums">{formatAssetAmount(balance.available)} available</span><span className="mono-nums text-muted">{formatAssetAmount(balance.total)} total</span></div>)}</div> : <p>No spot balances returned.</p>}</div>
                          <div className="liquidity-cex-inventory__location">
                            <div className="liquidity-cex-inventory__location-title">
                              <span>Futures{activeInstrument ? ` · ${activeInstrument}${isDefaultInstrument ? ' (default)' : ''}` : ''}</span>
                              <small>{selectedCexInventory.activeHedges.length} active hedge{selectedCexInventory.activeHedges.length === 1 ? '' : 's'}</small>
                            </div>
                            {selectedCexInventory.activeHedges.length > 0 ? <div className="liquidity-cex-inventory__assets">{selectedCexInventory.activeHedges.map((hedge, index) => <div key={`${hedge.transaction_id ?? index}-${hedge.instrument ?? hedge.venue ?? 'hedge'}`}><span>{hedge.instrument || hedge.venue || 'BTC perpetual'}</span><span>{hedge.direction || 'Hedge'}</span><span className="mono-nums text-muted">{formatBTC(Math.abs(hedge.size_btc ?? 0))}</span></div>)}</div> : <p>No active futures positions.</p>}
                          </div>
                        </>
                      );
                    })()}
                  </Tabs.Content>
                  {CEX_INVENTORY_PANES.filter(pane => pane.soon).map(pane => (
                    <Tabs.Content key={pane.id} value={pane.id}><CexInventoryComingSoon detail={pane.soon} /></Tabs.Content>
                  ))}
                </Tabs.Root>
                : <p className="liquidity-cex-inventory__empty">No connected CEX.</p>}
            </div>}
          </LiquidityCard>

          <LiquidityCard
            tone="lnd"
            marker="02"
            title="Mainnet Hub Liquidity"
            subtitle="On-chain wallet reserve"
            currentLabel="Current balance"
            current={liquidityLoading && !lndWallet ? <span className="lw-card__value is-muted">Loading…</span> : lndLiquidityError && !lndWallet ? <span className="lw-card__value is-error">Unavailable</span> : <strong className="lw-card__value">{formatHubBalance(lndOnChainSats, hubBalanceUnit)}</strong>}
            target={<TargetCell value={lndTargetBTC} />}
            coverage={hasFreshLndInventory ? coverageRatio(lndOnChainSats / 1e8, hubRequiredBitcoin) : null}
            atTarget={hubAtTarget}
            controls={<HubBalanceUnitToggle unit={hubBalanceUnit} onChange={setHubBalanceUnit} />}
            expand={{ expanded: hubInventoryExpanded, onToggle: () => toggleCard('hub'), label: 'Mainnet Hub liquidity', controls: 'hub-workspace' }}
            compact={boardCondensed || (expandedCard != null && !hubInventoryExpanded)}
          >
            {hubInventoryExpanded && (
              <div id="hub-workspace" className="hub-workspace lw-card__body">
                <div id="hub-inventory-details" className={`liquidity-hub-inventory ${hubBalanceUnit === 'sats' ? 'is-sats' : 'is-btc'}`} aria-label="Mainnet Hub address details">
                  {lndAddresses.length > 0
                    ? lndAddresses.map(address => (
                      <HubInventoryAddress
                        key={address.address}
                        label={address.label || 'Mainnet address'}
                        address={address.address}
                        balanceSat={address.balance_sat ?? 0}
                        balanceUnit={hubBalanceUnit}
                        whitelistedBy={address.whitelisted_by}
                      />
                    ))
                    : <p>No on-chain addresses returned by the Mainnet Hub.</p>}
                </div>

                <section className="hub-move" aria-labelledby="pool-transfer-heading">
                  <div className="hub-move__toolbar">
                    <div>
                      <h4 id="pool-transfer-heading">Move funds</h4>
                      <p>Fill the on-chain wallet from an exchange or external address, or drain BTC out of LND.</p>
                    </div>
                    <div className="hub-move__toolbar-aside">
                      <div className="hub-move__available">
                        <span>Available</span>
                        <strong className="mono-nums">{formatHubBalance(lndOnChainSats, hubBalanceUnit)}</strong>
                      </div>
                      <button
                        type="button"
                        className="hub-move__toggle"
                        aria-expanded={poolExpanded}
                        aria-controls="wallet-pool-controls"
                        onClick={() => setPoolExpanded(current => !current)}
                      >
                        <span>{poolExpanded ? 'Hide form' : 'Set up transfer'}</span>
                        <span className="hub-move__toggle-icon" aria-hidden="true">{poolExpanded ? '⌃' : '⌄'}</span>
                      </button>
                    </div>
                  </div>

                  {poolExpanded && (
                    <form id="wallet-pool-controls" onSubmit={submit} className="hub-move__form" noValidate>
                      <div className="hub-move__chooser" role="group" aria-label="Pool transfer direction">
                        <button type="button" aria-pressed={action === 'fill'} className={action === 'fill' ? 'is-selected' : ''} onClick={() => selectAction('fill')}>
                          <strong>Fill LND pool</strong>
                          <span>Send BTC into the hub wallet.</span>
                        </button>
                        <button type="button" aria-pressed={action === 'drain'} className={action === 'drain' ? 'is-selected' : ''} onClick={() => selectAction('drain')}>
                          <strong>Drain LND pool</strong>
                          <span>Send on-chain BTC out of LND.</span>
                        </button>
                      </div>

                      <div className="hub-move__route" role="group" aria-label="Transfer route">
                        <button type="button" aria-pressed={transferRoute === 'exchange'} className={transferRoute === 'exchange' ? 'is-selected' : ''} onClick={() => selectRoute('exchange')}>Connected exchange</button>
                        <button type="button" aria-pressed={transferRoute === 'manual'} className={transferRoute === 'manual' ? 'is-selected' : ''} onClick={() => selectRoute('manual')}>Manual address</button>
                      </div>

                      {action === 'fill' && transferRoute === 'manual' ? (
                        <div className="hub-move__deposit">
                          <span className="hub-move__label">LND deposit address</span>
                          {selectedDestination ? (
                            <div className="hub-move__deposit-body">
                              <LocalQrCode
                                value={`bitcoin:${selectedDestination}`}
                                alt="QR code for the LND Bitcoin deposit address"
                                size={148}
                                fallback="Could not generate QR code."
                              />
                              <div className="hub-move__deposit-address">
                                <span className="hub-move__label">Send Bitcoin to this address</span>
                                <div className="hub-move__deposit-value">
                                  <code>{selectedDestination}</code>
                                  <div className="liquidity-hub-inventory__address-actions">
                                    <HubAddressCopyButton address={selectedDestination} />
                                    <a
                                      href={bitcoinAddressExplorerUrl(selectedDestination)}
                                      target="_blank"
                                      rel="noreferrer"
                                      className="liquidity-hub-inventory__action"
                                      aria-label="View address on mempool.space"
                                      title="View on mempool.space"
                                    >
                                      <ExternalLinkIcon />
                                    </a>
                                  </div>
                                </div>
                              </div>
                            </div>
                          ) : (
                            <p className="hub-move__empty">No LND on-chain address available.</p>
                          )}
                        </div>
                      ) : (
                        <>
                          <div className="hub-move__fields">
                            {transferRoute === 'exchange' ? (
                              <label>
                                <span>Exchange account</span>
                                <select value={selectedExchangeID} onChange={event => { setSelectedExchangeID(event.target.value); setFeedback(null); }} disabled={loadingAccounts || connectedExchanges.length === 0}>
                                  {loadingAccounts && <option>Loading connections…</option>}
                                  {!loadingAccounts && connectedExchanges.length === 0 && <option>No connected exchange available</option>}
                                  {connectedExchanges.map(account => <option key={account.id} value={account.id}>{account.provider}</option>)}
                                </select>
                              </label>
                            ) : (
                              <label>
                                <span>{action === 'fill' ? 'Source BTC address' : 'Destination BTC address'}</span>
                                <input type="text" value={manualAddress} onChange={event => { setManualAddress(event.target.value); setFeedback(null); }} placeholder="Paste a Bitcoin address" />
                              </label>
                            )}
                            <label>
                              <span>Amount to move</span>
                              <div className="hub-move__amount">
                                <input
                                  type="number"
                                  inputMode="decimal"
                                  min="0"
                                  step="any"
                                  value={amount}
                                  onChange={event => { setAmount(event.target.value); setFeedback(null); }}
                                  placeholder={hubBalanceUnit === 'sats' ? '0' : '0.00000000'}
                                  className="mono-nums"
                                  aria-label="Amount to move"
                                />
                                <span>{hubBalanceUnit === 'sats' ? 'sats' : 'BTC'}</span>
                              </div>
                            </label>
                            {!(transferRoute === 'manual' && action === 'drain') && (
                              <label className="hub-move__destination">
                                <span>Destination BTC address</span>
                                <select value={selectedDestination} onChange={event => { setSelectedDestination(event.target.value); setFeedback(null); }} disabled={loadingDestination || destinationOptions.length === 0}>
                                  {loadingDestination && <option>Loading BTC addresses…</option>}
                                  {!loadingDestination && destinationOptions.length === 0 && <option>No BTC destination address available</option>}
                                  {destinationOptions.map(option => <option key={option.address} value={option.address}>{option.label} · {option.network} · {shortAddress(option.address)}</option>)}
                                </select>
                              </label>
                            )}
                          </div>

                          <div className="hub-move__review">
                            <div className="hub-move__path">
                              <div><span>From</span><strong>{sourceLabel}</strong></div>
                              <i aria-hidden="true">→</i>
                              <div><span>To</span><strong>{destinationLabel}</strong></div>
                            </div>
                            <div className="hub-move__submit">
                              <p>Creates a request only; funds are not sent yet.</p>
                              <button type="submit">Create transfer request</button>
                            </div>
                          </div>
                        </>
                      )}

                      {loadError && <p className="hub-move__alert" role="alert">{errorMessage(loadError)}</p>}
                      {feedback && <p className="hub-move__notice" role="status">{feedback}</p>}
                    </form>
                  )}
                </section>
              </div>
            )}
          </LiquidityCard>

          <LiquidityCard
            tone="lightning"
            marker="03"
            title="Lightning Channel Liquidity"
            subtitle="Ready-to-route capacity"
            currentLabel="Channel balance"
            current={liquidityLoading && !lndWallet ? <span className="lw-card__value is-muted">Loading…</span> : lndLiquidityError && !lndWallet ? <span className="lw-card__value is-error">Unavailable</span> : <strong className="lw-card__value">{formatBTC(routingCapacitySats / 1e8)}</strong>}
            target={<TargetCell value={lndTargetBTC} />}
            coverage={hasFreshLndInventory ? coverageRatio(selectedRoutingOutboundSat / 1e8, swapRequiredBitcoin) : null}
            atTarget={lightningAtTarget}
            expand={{ expanded: lightningInventoryExpanded, onToggle: () => toggleCard('lightning'), label: 'Lightning liquidity', controls: 'lightning-inventory-details' }}
            compact={boardCondensed || (expandedCard != null && !lightningInventoryExpanded)}
          >
            {lightningInventoryExpanded && <Tabs.Root id="lightning-inventory-details" className="lightning-workspace lw-card__body" aria-label="Lightning channel workspace" value={lightningPath} onValueChange={path => setLightningPath(path as TransactionalLiquiditySource)}>
              <Tabs.List className="lightning-workspace__chooser" aria-label="Lightning liquidity path">
                <Tabs.Trigger value="own_channels">
                  <strong>Own liquidity</strong>
                  <span>Open channels funded from your LND on-chain wallet.</span>
                  {lightningRoutingSource === 'own_channels' && <em>Used for routing</em>}
                </Tabs.Trigger>
                <Tabs.Trigger value="lsp_channel">
                  <strong>LSP channel</strong>
                  <span>Buy inbound capacity from Amboss Magma or register an existing LSP channel.</span>
                  {lightningRoutingSource === 'lsp_channel' && <em>Used for routing</em>}
                </Tabs.Trigger>
              </Tabs.List>

              {lightningPath === 'own_channels' && <Tabs.Content value="own_channels" className="lightning-workspace__pane">
                <div className="lightning-workspace__toolbar">
                  <div>
                    <h4>Own Lightning channels</h4>
                    <p>These channels spend your own on-chain BTC. Close unused peers here, or open a new channel below.</p>
                  </div>
                  {lightningRoutingSource === 'own_channels'
                    ? null
                    : <button type="button" disabled={saveRoute.busy} onClick={() => persistLightningRoutingSource('own_channels')}>{saveRoute.busy ? 'Saving…' : 'Use own channels for routing'}</button>}
                </div>
                {ownLiquidityChannels.length > 0 && <LightningSplit outboundSat={ownOutboundSats} inboundSat={ownInboundSats} />}
                {ownLiquidityChannels.length > 0
                  ? ownLiquidityChannels.map(channel => (
                    <LightningChannelRow
                      key={channel.channel_point}
                      channel={channel}
                      closing={closeChannel.busyKey === channel.channel_point}
                      onClose={() => void submitCloseChannel(channel.channel_point, false)}
                      onForceClose={() => void submitCloseChannel(channel.channel_point, true)}
                    />
                  ))
                  : <p className="lightning-workspace__empty">No own-liquidity channels yet. Open one below with funds from the Mainnet Hub wallet.</p>}
                {pendingChannels.length > 0 && <section className="lightning-pending" aria-label="Pending channels">
                  <h5>Pending confirmation</h5>
                  {pendingChannels.map(channel => (
                    <div key={`${channel.remote_pubkey}-${channel.state}`} className="lightning-pending__row">
                      <strong>{channel.remote_alias || shortAddress(channel.remote_pubkey)}</strong>
                      <span>{channel.state || 'pending'}</span>
                      <span>{formatSats(channel.capacity_sat)}</span>
                    </div>
                  ))}
                </section>}
                <form onSubmit={event => void submitOpenChannel(event)} className="lightning-open-form" noValidate>
                  <div className="lightning-open-form__intro">
                    <div className="lightning-open-form__intro-copy">
                      <h5>Open a channel</h5>
                      <p>Funds come from the LND on-chain wallet. The channel stays pending until the funding transaction confirms.</p>
                    </div>
                    <button type="button" className="lightning-open-form__toggle" aria-expanded={openChannelFormExpanded} aria-controls="open-channel-form-details" onClick={() => setOpenChannelFormExpanded(current => !current)}>
                      <span>{openChannelFormExpanded ? 'Hide form' : 'Configure'}</span>
                      <span className="lightning-open-form__toggle-icon" aria-hidden="true">{openChannelFormExpanded ? '⌃' : '⌄'}</span>
                    </button>
                  </div>
                  {openChannelFormExpanded && <div id="open-channel-form-details" className="lightning-open-form__details">
                    <label><span>Public node (optional)</span><select {...channelForm.register('presetID')}><option value="">Manual connection details</option>{channelPresets.map(preset => <option key={preset.id} value={preset.id}>{preset.name}</option>)}</select></label>
                    {selectedChannelPreset && <div className="lightning-open-form__preset"><div><span>{selectedChannelPreset.name}</span> · {selectedChannelPreset.peer_host}</div><div>Minimum funding: {formatSats(selectedChannelPreset.min_funding_amount_sat)}</div>{selectedChannelPreset.warning && <div className="text-peach">{selectedChannelPreset.warning}</div>}<a href={selectedChannelPreset.source_url} target="_blank" rel="noreferrer">Source · verified {selectedChannelPreset.verified_at}</a></div>}
                    <label><span>Node pubkey</span><input disabled={!!selectedChannelPreset} {...channelForm.register('nodePubkey')} placeholder="Remote node public key" /></label>
                    <label><span>Peer host (optional)</span><input disabled={!!selectedChannelPreset} {...channelForm.register('peerHost')} placeholder="node.example:9735" /></label>
                    <label><span>Local funding (sats)</span><input type="number" min="1" step="1" {...channelForm.register('fundingSats')} placeholder="1000000" /></label>
                    <div className="lightning-open-form__pair">
                      <label><span>Push sats</span><input type="number" min="0" step="1" {...channelForm.register('pushSats')} placeholder="0" /></label>
                      <label><span>Fee (sat/vB)</span><input type="number" min="1" step="1" {...channelForm.register('feeRate')} /></label>
                    </div>
                    <label className="lightning-open-form__check"><input type="checkbox" {...channelForm.register('private')} /> Private channel</label>
                    <div className="lightning-open-form__submit"><button type="submit" disabled={openChannel.busy}>{openChannel.busy ? 'Opening channel…' : 'Open channel'}</button><span>A confirmation is required before LND receives the request.</span></div>
                  </div>}
                </form>
                {(channelReport.error || channelReport.notice) && <p className={channelReport.error ? 'lightning-workspace__alert' : 'lightning-workspace__notice'} role={channelReport.error ? 'alert' : 'status'}>{channelReport.error || channelReport.notice}</p>}
              </Tabs.Content>}

              {lightningPath === 'lsp_channel' && <Tabs.Content value="lsp_channel" className="lightning-workspace__pane">
                <section className="lightning-lsp-form" aria-labelledby="magma-lsp-heading">
                  <div className="lightning-workspace__toolbar">
                    <div>
                      <h4 id="magma-lsp-heading">Open via Amboss Magma</h4>
                      <p>Buy inbound capacity through Magma&apos;s BLIP-0051 API, then pay the returned invoice from LND or manually.</p>
                    </div>
                  </div>
                  {magmaInfoLoading && <p className="text-muted lw-text-xs">Loading Magma quote info…</p>}
                  {magmaInfoQuery.error && <p className="lightning-workspace__alert" role="alert">{errorMessage(magmaInfoQuery.error)}</p>}
                  {!magmaChainReady && !magmaInfoLoading && (
                    <p className="lightning-workspace__alert" role="alert">
                      LND is still syncing to chain{magmaBlockHeight ? ` (block ${magmaBlockHeight.toLocaleString()})` : ''}. Magma orders stay disabled until sync completes so invoices can be paid and new channels are recognized.
                    </p>
                  )}
                  {magmaChainReady && !magmaWalletReady && !magmaInfoLoading && (
                    <p className="lightning-workspace__alert" role="alert">
                      LND has no spendable Lightning balance to pay a Magma invoice (outbound {formatSats(magmaOutboundSat)}, confirmed wallet {formatSats(magmaConfirmedSat)}). Magma orders stay disabled until outbound channel liquidity is available.
                    </p>
                  )}
                  {magmaInfo && !magmaInfoLoading && (
                    <p className="lw-text-xs text-muted">
                      Inbound range {formatSats(Number(magmaInfo.info?.min_initial_lsp_balance_sat || 0))} – {formatSats(Number(magmaInfo.info?.max_initial_lsp_balance_sat || 0))}
                      {' · '}
                      Node {shortAddress(magmaInfo.public_key)}
                      {' · '}
                      Chain {magmaChainReady ? 'synced' : 'syncing'}
                    </p>
                  )}
                  <form onSubmit={event => void createMagmaOrder(event)}>
                    <div className="lightning-lsp-form__fees">
                      <label><span>Seller pool</span>
                        <select aria-label="Magma seller pool" {...magmaForm.register('pool')}>
                          <option value="recommended">Recommended</option>
                          <option value="cheapest">Cheapest</option>
                        </select>
                      </label>
                      <label><span>Inbound capacity (sats)</span>
                        <input type="number" min="1" aria-label="Inbound capacity (sats)" {...magmaForm.register('inboundSats')} />
                      </label>
                      <label><span>Channel expiry (blocks)</span>
                        <input type="number" min="1" aria-label="Channel expiry (blocks)" {...magmaForm.register('expiryBlocks')} />
                      </label>
                    </div>
                    <label className="lightning-open-form__check"><input type="checkbox" {...magmaForm.register('privateChannel')} /> Private channel</label>
                    <div className="lightning-lsp-form__actions">
                      <button type="submit" disabled={createOrder.busy || magmaInfoLoading || !magmaCanCreate}>{createOrder.busy ? 'Creating order…' : 'Create Magma order'}</button>
                    </div>
                  </form>
                  <div className="lightning-workspace__toolbar">
                    <div>
                      <h4>Marketplace offers</h4>
                      <p>Live sell offers from the Magma book. Pick one to prefill the order form within that seller&apos;s conditions.</p>
                    </div>
                    <button type="button" disabled={magmaOffersLoading} onClick={() => void magmaOffersQuery.refetch()}>{magmaOffersLoading ? 'Refreshing…' : 'Refresh offers'}</button>
                  </div>
                  {magmaOffersQuery.error && !magmaOffersLoading && <p className="lightning-workspace__alert" role="alert">{errorMessage(magmaOffersQuery.error)}</p>}
                  {!magmaOffersLoading && !magmaOffersQuery.error && magmaOffers.length === 0 && (
                    <p className="text-muted lw-text-xs">No enabled sell offers on the Magma book right now.</p>
                  )}
                  {magmaOffers.length > 0 && (
                    <table className="w-full lw-text-xs">
                      <thead>
                        <tr className="text-left text-muted">
                          <th className="py-1 pr-2 font-normal">Seller</th>
                          <th className="py-1 pr-2 font-normal">Score</th>
                          <th className="py-1 pr-2 font-normal">Base fee</th>
                          <th className="py-1 pr-2 font-normal">Fee rate (ppm)</th>
                          <th className="py-1 pr-2 font-normal">Size range</th>
                          <th className="py-1 pr-2 font-normal">Min expiry (blocks)</th>
                          <th className="py-1 font-normal"><span className="sr-only">Use offer</span></th>
                        </tr>
                      </thead>
                      <tbody>
                        {magmaOffers.map(offer => (
                          <tr key={offer.id} className="border-t border-white/10">
                            <td className="py-1 pr-2"><code title={offer.seller_pubkey}>{shortAddress(offer.seller_pubkey)}</code></td>
                            <td className="py-1 pr-2">{offer.seller_score}</td>
                            <td className="py-1 pr-2">{offer.base_fee} sat{offer.base_fee_cap != null ? ` (cap ${offer.base_fee_cap})` : ''}</td>
                            <td className="py-1 pr-2">{offer.fee_rate}{offer.fee_rate_cap != null ? ` (cap ${offer.fee_rate_cap})` : ''}</td>
                            <td className="py-1 pr-2">{formatSats(offer.min_size_sat)} – {formatSats(offer.max_size_sat)}</td>
                            <td className="py-1 pr-2">{offer.min_block_length}</td>
                            <td className="py-1"><button type="button" onClick={() => applyMagmaOffer(offer)}>Use</button></td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  )}
                  {magmaOrder && (
                    <article className="lightning-channel">
                      <header>
                        <div>
                          <strong>Magma order {shortAddress(magmaOrder.order_id)}</strong>
                          <span>{magmaOrder.order_state}{magmaOrder.payment_state ? ` · ${magmaOrder.payment_state}` : ''}</span>
                        </div>
                      </header>
                      <dl>
                        <div><dt>Total cost</dt><dd>{formatSats(magmaOrder.order_total_sat)}</dd></div>
                        <div><dt>Service fee</dt><dd>{formatSats(magmaOrder.fee_total_sat)}</dd></div>
                        <div><dt>Inbound</dt><dd>{formatSats(magmaOrder.lsp_balance_sat)}</dd></div>
                        {magmaOrder.funding_outpoint && <div><dt>Funding outpoint</dt><dd><code>{magmaOrder.funding_outpoint}</code></dd></div>}
                      </dl>
                      {magmaOrder.bolt11_invoice && !MAGMA_FINAL_STATES.includes(magmaOrder.order_state) && (
                        <div className="lightning-lsp-form__actions">
                          <button type="button" disabled={payOrder.busy || !magmaWalletReady || magmaOutboundSat < (magmaOrder.order_total_sat || 0) || ['HOLD', 'PAID'].includes(magmaOrder.payment_state)} onClick={payMagmaOrderFromLnd}>{payOrder.busy ? 'Paying…' : 'Pay from LND'}</button>
                          <button type="button" onClick={() => void copyMagmaInvoice()}>Copy invoice</button>
                        </div>
                      )}
                      {magmaOrder.auto_registered && <p className="lightning-workspace__notice" role="status">Registered as the active LSP channel.</p>}
                    </article>
                  )}
                  {magmaNotice && <p className="lightning-workspace__notice" role="status">{magmaNotice}</p>}
                </section>
                <div className="lightning-workspace__toolbar">
                  <div>
                    <h4>Registered LSP channel</h4>
                    <p>Pick a live LND channel that an LSP already opened. The monitor uses it for inbound liquidity and submarine-swap fee limits.</p>
                  </div>
                  {lightningRoutingSource === 'lsp_channel'
                    ? null
                    : <button type="button" disabled={saveRoute.busy || !lspStatus?.configured} onClick={() => persistLightningRoutingSource('lsp_channel')}>{saveRoute.busy ? 'Saving…' : 'Use LSP channel for routing'}</button>}
                </div>
                {lspStatus?.lsp_healthy && <div className="lightning-lsp-status is-healthy">LSP channel active</div>}
                {lspStatus?.configured && lspStatus.enabled && !lspStatus.lsp_healthy && lspStatus.reason && (
                  <div className="lightning-lsp-status">{lspStatus.reason}</div>
                )}
                {lspLiquidityChannel && <article className="lightning-channel">
                  <header>
                    <div>
                      <strong>{lspConfig.provider_label || lspLiquidityChannel.remote_alias || shortAddress(lspLiquidityChannel.remote_pubkey)}</strong>
                      <span>{lspLiquidityChannel.active ? 'Active' : 'Inactive'}{lspLiquidityChannel.private ? ' · Private' : ''}</span>
                    </div>
                    <code title={lspLiquidityChannel.channel_point}>{shortAddress(lspLiquidityChannel.channel_point)}</code>
                  </header>
                  <LightningSplit outboundSat={lspStatus?.usable_outbound_sat ?? lspLiquidityChannel.local_balance_sat} inboundSat={lspStatus?.usable_inbound_sat ?? lspLiquidityChannel.remote_balance_sat} />
                  <dl>
                    <div><dt>Capacity</dt><dd>{formatSats(lspLiquidityChannel.capacity_sat)}</dd></div>
                    <div><dt>Usable outbound</dt><dd>{formatSats(lspStatus?.usable_outbound_sat ?? lspLiquidityChannel.local_balance_sat)}</dd></div>
                    <div><dt>Usable inbound</dt><dd>{formatSats(lspStatus?.usable_inbound_sat ?? lspLiquidityChannel.remote_balance_sat)}</dd></div>
                  </dl>
                </article>}
                <form className="lightning-lsp-form" onSubmit={event => void lspForm.handleSubmit(config => saveLspChannel(config, 'LSP channel monitoring configuration saved.'))(event)}>
                  <h5>Register or update</h5>
                  <label><span>LND channel</span><select aria-label="LND channel" value={lspConfig.channel_point} onChange={event => selectLspCandidate(event.target.value)}>
                    <option value="">Choose a live LND channel…</option>
                    {channels.map(channel => <option key={channel.channel_point} value={channel.channel_point}>{channel.remote_alias || shortAddress(channel.remote_pubkey)} · {formatSats(channel.capacity_sat)} · {channel.active ? 'active' : 'inactive'}</option>)}
                  </select></label>
                  <div className="lightning-lsp-form__fees">
                    <label><span>Headroom (sats)</span><input type="number" min="0" aria-label="Headroom (sats)" {...lspForm.register('headroom_sat', { setValueAs: Number })} /></label>
                    <label><span>Maximum fee (sats)</span><input type="number" min="1" aria-label="Maximum fee (sats)" {...lspForm.register('max_swap_fee_sat', { setValueAs: Number })} /></label>
                    <label><span>Maximum fee (ppm)</span><input type="number" min="1" aria-label="Maximum fee (ppm)" {...lspForm.register('max_swap_fee_ppm', { setValueAs: Number })} /></label>
                  </div>
                  {lspStatus?.configured && <div className="lightning-lsp-form__stats"><span>LSP outbound {formatSats(lspStatus.lsp_outbound_sat)}</span><span>LSP inbound {formatSats(lspStatus.lsp_inbound_sat)}</span></div>}
                  {incompleteSwaps.length > 0 && <p className="lightning-workspace__warn">{incompleteSwaps.length} incomplete or refund-pending submarine swap(s) require attention.</p>}
                  <div className="lightning-lsp-form__actions">
                    <button type="submit" disabled={saveLsp.busy || !lspConfig.channel_point}>{saveLsp.busy ? 'Saving…' : 'Save LSP selection'}</button>
                    {lspStatus?.configured && <button type="button" disabled={saveLsp.busy} onClick={() => saveLspChannel(emptyLSPConfig, 'LSP channel registration cleared.')}>Clear registration</button>}
                  </div>
                </form>
                {lspPaneMessage && <p className={lspPaneError ? 'lightning-workspace__alert' : 'lightning-workspace__notice'} role={lspPaneError ? 'alert' : 'status'}>{lspPaneMessage}</p>}
              </Tabs.Content>}
            </Tabs.Root>}
          </LiquidityCard>

          <LiquidityCard
            tone="dex"
            marker="04"
            title="DEX Wallet / Pending Contracts"
            subtitle="Settlement collateral"
            currentLabel="Current"
            current={liquidityLoading && !dexPendingLiquidity ? <span className="lw-card__value is-muted">Loading…</span> : dexPendingLiquidity ? <strong className="lw-card__value">{formatBTC(dexPendingLiquidity.btc_value)}</strong> : <span className="lw-card__value is-error">Unavailable</span>}
            target={<TargetCell value={formatBTC(0)} />}
            coverage={dexPendingLiquidity ? coverageRatio(dexPendingLiquidity.btc_value, 0) : null}
            atTarget={dexAtTarget}
            compact={boardCondensed || expandedCard != null}
          />
        </div>
      </section>

      <section aria-label="Liquidity settings" className="liquidity-management">

        <section aria-labelledby="transactional-liquidity-heading" className="liquidity-settings-card lw-panel">
          <div className="lt-header">
            <div className="min-w-0">
              <h4 id="transactional-liquidity-heading" className="lw-panel__title">Transactional liquidity target</h4>
              <p className="lw-panel__desc">The fiat amount per trade that the liquidity targets and routing matrix are sized for.</p>
            </div>
            {transactionalLoading && <span className="lw-muted">Loading…</span>}
            {!transactionalLoading && transactionalSettings && !transactionalEditing && (
              <button type="button" className="lt-button" onClick={() => { setTransactionalEditing(true); setTransactionalReport({}); }}>Edit</button>
            )}
          </div>

          {!transactionalLoading && transactionalSettings && !transactionalEditing && (
            <dl className="lt-summary">
              <div>
                <dt>Target</dt>
                <dd>
                  {transactionalAmount != null ? <strong>{formatFiatValue(transactionalAmount, transactionalSettings.fiat_currency)}</strong> : <span className="is-empty">Not configured</span>}
                  {transactionalSettings.amount_source === 'capped_volume' && <small>Max position</small>}
                </dd>
              </div>
              <div><dt>Direction</dt><dd className="capitalize">{transactionalSettings.target_direction ?? 'bid'}</dd></div>
              <div>
                <dt>Mode</dt>
                <dd>
                  {transactionalSettings.trade_mode === 'hedgeless_double_collateral' ? 'Hedgeless' : 'Hedgefull'}
                  {transactionalSettings.trade_mode === 'hedgefull_single_collateral' && <small>{transactionalSettings.coupled_hedge ? 'Coupled hedge' : 'Independent hedge'}</small>}
                </dd>
              </div>
              <div><dt>Routing</dt><dd>{formatRoutingProfiles(routingProfiles)}</dd></div>
              {swapRoutingEnabled(routingProfiles) && <div><dt>Lightning</dt><dd>{transactionalSettings.lightning_liquidity_source === 'lsp_channel' ? 'LSP collateral' : 'Own collateral'}</dd></div>}
            </dl>
          )}

          {(!transactionalSettings || transactionalEditing || transactionalLoading) && <form onSubmit={event => void saveTransactionalSettings(event)} className="lt-form" noValidate>
            <div className="lt-form__grid">
              <div className="lt-field lt-field--amount">
                <span className="lt-field__label">Amount</span>
                <div className="lt-amount">
                  <SegmentedControl
                    label="Amount source"
                    field={targetForm.register('amount_source')}
                    value={target.amount_source}
                    options={AMOUNT_SOURCE_OPTIONS}
                  />
                  <div className="lt-amount__input">
                    <label className="contents">
                      <span className="sr-only">Transactional liquidity ({target.fiat_currency})</span>
                      {target.amount_source === 'capped_volume'
                        ? <input key="capped" type="number" readOnly value={maxFiatLimit || ''} placeholder="Not set" className="mono-nums" />
                        : <input
                          key="custom"
                          type="number"
                          min={0}
                          max={999999}
                          step={50}
                          inputMode="numeric"
                          placeholder="0"
                          className="mono-nums"
                          {...targetForm.register('amount_fiat', { onChange: event => targetForm.setValue('amount_fiat', event.target.value.slice(0, 6), { shouldDirty: true }) })}
                        />}
                    </label>
                    <select aria-label="Preferred fiat" {...targetForm.register('fiat_currency')}>
                      {FIAT_OPTIONS.map(currency => <option key={currency} value={currency}>{currency}</option>)}
                    </select>
                  </div>
                </div>
                {target.amount_source === 'capped_volume' && <p className="lt-field__hint">Uses the Max Position Size (Fiat) from Settings.</p>}
              </div>

              <div className="lt-field">
                <span className="lt-field__label">Direction</span>
                <SegmentedControl
                  label="Target direction"
                  field={targetForm.register('target_direction')}
                  value={target.target_direction}
                  options={TARGET_DIRECTION_OPTIONS}
                />
              </div>

              <div className="lt-field">
                <span className="lt-field__label">Mode</span>
                <SegmentedControl
                  label="Trade mode"
                  field={targetForm.register('trade_mode', { onChange: followTradeMode })}
                  value={target.trade_mode}
                  options={TRADE_MODE_OPTIONS}
                />
                {target.trade_mode === 'hedgefull_single_collateral' && (
                  <label className="lt-check">
                    <input type="checkbox" {...targetForm.register('coupled_hedge')} />
                    Coupled hedge
                  </label>
                )}
              </div>

              <div className="lt-field">
                <span className="lt-field__label">Routing</span>
                <div className="lt-chips" role="group" aria-label="Supported routing profiles">
                  {routingProfileOptions(target.trade_mode).map(option => {
                    const selected = target.supported_routing_profiles.includes(option.value);
                    return (
                      <button
                        key={option.value}
                        type="button"
                        aria-pressed={selected}
                        aria-label={`${option.label} routing`}
                        className={selected ? 'is-selected' : ''}
                        onClick={() => toggleRoutingProfile(option.value)}
                      >
                        {option.label}
                      </button>
                    );
                  })}
                </div>
              </div>

              {swapRoutingEnabled(target.supported_routing_profiles) && (
                <div className="lt-field">
                  <span className="lt-field__label">Lightning</span>
                  <SegmentedControl
                    label="Lightning liquidity source"
                    field={targetForm.register('lightning_liquidity_source')}
                    value={target.lightning_liquidity_source}
                    options={LIGHTNING_SOURCE_OPTIONS}
                  />
                </div>
              )}
            </div>

            <div className="lt-form__footer">
              <span className="lt-form__meta">Miner fees: Economic</span>
              <div className="lt-form__actions">
                {transactionalSettings && <button type="button" className="lt-button" onClick={cancelTransactionalEditing} disabled={saveTarget.busy}>Cancel</button>}
                <button type="submit" className="lt-button lt-button--primary" disabled={saveTarget.busy || transactionalLoading}>{saveTarget.busy ? 'Saving…' : 'Save'}</button>
              </div>
            </div>
          </form>}

          {(transactionalNotice || transactionalError) && <div className="lt-feedback" aria-live="polite">{transactionalNotice && <span className="text-green">{transactionalNotice}</span>}{transactionalError && <span className="text-red">{transactionalError}</span>}</div>}
        </section>

        <PaymentNotificationsSetting />
      </section>

      <section aria-labelledby="routing-matrix-heading" className="routing-matrix lw-panel">
        <div className="routing-matrix__header">
          <div>
            <h4 id="routing-matrix-heading">Routing matrix</h4>
            <p>Capital needed for the target, and which routes can trade right now.</p>
          </div>
        </div>
        {!transactionalSettings ? (
          <p className="routing-matrix__empty">Save a transactional liquidity target to calculate routing requirements.</p>
        ) : (
          <>
            <div className="routing-matrix__totals" aria-label="Routing capital requirements">
              <div><span>Total required capital</span><strong>{requiredCapital == null ? 'Waiting for price' : formatFiatValue(requiredCapital, transactionalSettings.fiat_currency)}</strong></div>
              <div><span>Total required fiat</span><strong>{requiredFiat == null ? 'Not configured' : formatFiatValue(requiredFiat, transactionalSettings.fiat_currency)}</strong></div>
              <div><span>Total required bitcoin</span><strong>{requiredBitcoin == null ? 'Waiting for price' : formatBTC(requiredBitcoin)}</strong></div>
            </div>
            <div className="routing-matrix__profiles" aria-label="Available routing profiles">
              {routingProfiles.map(profile => {
                const option = ROUTING_PROFILE_OPTIONS.find(item => item.value === profile);
                const details = routingMatrixDetails(profile, transactionalSettings.trade_mode);
                const status = routingProfileStatus[profile];
                return <article key={profile} className={`routing-matrix__profile ${status.ready ? 'is-ready' : 'is-blocked'}`}>
                  <span className="routing-matrix__profile-status" role="img" aria-label={status.ready ? `${option?.label ?? profile} requirements met` : `${option?.label ?? profile} requirements not met`} title={status.ready ? 'Requirements met' : 'Requirements not met'}>{status.ready ? '✓' : '×'}</span>
                  <strong>{option?.label ?? profile}</strong>
                  <span>{details.route}</span>
                  <small>{details.requirement}</small>
                  <em>{status.detail}</em>
                </article>;
              })}
            </div>
          </>
        )}
      </section>
    </div>
  );
}

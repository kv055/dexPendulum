import { useCallback, useEffect, useMemo, useReducer, useRef, useState, type DragEvent, type ReactNode, type SetStateAction } from 'react';
import { TelegramBotSection } from './TelegramBotSection';
import { PhonePushSetupSection } from './PhonePushSetupSection';
import {
  createAccount,
  createAPIKey,
  closeLNDChannel,
  createLNDWalletAddress,
  createPasskey,
  createSeed,
  createBankAccount,
  createTOTPSecret,
  deleteAccount,
  deleteAPIKey,
  deleteBankAccount,
  deletePasskey,
  deleteSeed,
  deleteTOTPSecret,
  downloadBisqAccountFile,
  fetchCexBalances,
  fetchCexDepositAddresses,
  fetchCexHedgePositions,
  fetchCexSpotTrades,
  fetchCexWithdrawalAddresses,
  fetchLNDWalletState,
  fetchLNDChannelPresets,
  fetchLNDWalletStatus,
  fetchServiceVersions,
  fetchTradingAccounts,
  revealTradingAccountCredentials,
  revealTradingAccountSecrets,
  fetchBisqPaymentAccounts,
  fetchBisqPaymentMethods,
  fetchBisqPaymentAccountForm,
  fetchPaymentMethods,
  createBisqPaymentAccount,
  deletePaymentMethodChatTemplate,
  deleteBisqPaymentAccount,
  upsertBisqPaymentAccountMapping,
  fetchDexConnections,
  fetchBisqPaymentAccountMappings,
  fetchPaymentMethodChatTemplates,
  initLNDWallet,
  openLNDChannel,
  runAccountHealthCheck,
  updateAccount,
  updateAPIKey,
  updateBankAccount,
  updatePaymentMethod,
  updatePaymentMethodChatTemplate,
  reorderPaymentAccounts,
  updatePasskey,
  updateSeed,
  updateTOTPSecret,
  } from '../utils/api';
import { normalizePemInput, pemInputNeedsNormalization } from '../utils/pemInput';
import { emailFormatError, ibanFormatError } from '../utils/validators';
import type {
  CexBalancesResponse,
  CexDepositAddress,
  CexHedgePosition,
  CexHedgePositionsResponse,
  CexSpotTrade,
  CexWithdrawalAddress,
  LNDWalletState,
  LNDWalletStatus,
  LNDChannelPreset,
  ServiceVersions,
  TradingAccount,
  TradingAccountCredentialReveal,
  TradingAccountKeyPermissionResult,
  TradingBankAccount,
  BisqPaymentAccount,
  BisqPaymentMethod,
  BisqPaymentAccountForm,
  PaymentMethodRow,
  PaymentMethodChatTemplate,
  PaymentMethodUpdatePayload,
} from '../types';
import { useFilters } from '../hooks/useFilters';
import { useOptionalCEXPermissions } from '../hooks/useCEXPermissions';
import {
  CollapsibleSection,
  DetailTabsBar,
  InfoRow,
  InfoRowList,
  SecretField,
  SectionState,
  StatTile,
} from './accounts/AccountDetailPrimitives';
import type { DetailTab } from './accounts/AccountDetailPrimitives';
import { BisqWalletSection } from './accounts/BisqWalletSection';
import { DexConnectionsPanel } from './accounts/DexConnectionsPanel';
import { connectionCounts } from './accounts/dexConnectionCounts';
import type { DexConnectionReport } from '../api/takerControllerContract';
import {
  LND_WALLET_PROVIDER,
  TRADING_CATEGORIES,
  categoryRank,
  chatExchangeForProvider,
  chatExchangeLabel,
  groupedCreatableProviders,
  isBisq1Provider,
  isBisq2Provider,
  isBisqProvider,
  isHodlHodlProvider,
  isLndWalletProvider,
  isLocalWalletProvider,
  isPaymentCategory,
  isRobosatsProvider,
  providerLabel,
  providerOptionsForValue,
  showContactFieldsForProvider,
  showDexIdentitySections,
  usesAPIKeysAtCreate,
  type ProviderOption,
} from '../features/trading/providerRegistry';

const TAB_STORAGE_KEY = 'tradingAccounts.activeTab';

const inputCls =
  'w-full rounded-md border border-border bg-bg px-3 py-2 text-sm text-text outline-none focus:border-accent';
const textareaCls =
  'w-full rounded-md border border-border bg-bg px-2 py-1.5 text-xs text-text outline-none focus:border-accent min-h-16';
const compactInputCls =
  'w-full rounded-md border border-border bg-bg px-2 py-1.5 text-xs text-text outline-none focus:border-accent';
const buttonCls =
  'rounded-md border border-border bg-bg px-3 py-2 text-sm font-medium text-text transition hover:bg-surface';
const compactButtonCls =
  'rounded-md border border-border bg-bg px-2 py-1 text-xs font-medium text-text transition hover:bg-surface';
const compactPrimaryButtonCls =
  'rounded-md border border-accent bg-accent/10 px-2 py-1 text-xs font-medium text-accent transition hover:bg-accent/20';
const primaryButtonCls =
  'rounded-md border border-accent bg-accent/10 px-3 py-2 text-sm font-medium text-accent transition hover:bg-accent/20';

type BisqLink = { payment_method_name: string; currency: string; bisq_payment_account_id: string };

// The link badges are secondary: a failed links request yields null instead of
// failing the whole Bisq section.
function fetchBisqLinks(): Promise<BisqLink[] | null> {
  return fetchBisqPaymentAccountMappings().then(response => response.mappings, () => null);
}

function formatDate(value: string | null | undefined) {
  if (!value) return '—';
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? value : d.toLocaleString();
}

function formatRelativeTime(value: string | null | undefined) {
  if (!value) return null;
  const ms = Date.now() - new Date(value).getTime();
  if (!Number.isFinite(ms) || ms < 0) return null;
  const minutes = Math.floor(ms / 60_000);
  if (minutes < 1) return 'just now';
  if (minutes < 60) return `${minutes}m ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours}h ago`;
  return `${Math.floor(hours / 24)}d ago`;
}

function formatAccountHeaderDate(value: string | null | undefined) {
  if (!value) return '—';
  const d = new Date(value);
  return Number.isNaN(d.getTime())
    ? value
    : d.toLocaleString(undefined, {
        year: 'numeric',
        month: 'numeric',
        day: 'numeric',
        hour: '2-digit',
        minute: '2-digit',
      });
}


function createPlaceholderAccount(provider: string, category: string, id: number): TradingAccount {
  return {
    id,
    provider,
    category,
    payment_priority: 0,
    is_active: true,
    notification_channels: null,
    email: null,
    password: null,
    phone: null,
    payment_tag: null,
    is_healthy: false,
    last_health_check: null,
    created_at: '',
    updated_at: '',
    totp_secrets: [],
    passkey_credentials: [],
    seeds: [],
    api_keys: [],
    account_file_backup: null,
    lnd_channel_backup: null,
    bank_accounts: [],
  };
}

function withInfrastructureAccounts(accounts: TradingAccount[]): TradingAccount[] {
  // 'Internal Infrastructure' is not stored in the DB (not in the CHECK constraint),
  // so force it on any LND wallet row that comes back with the wrong category.
  const result = accounts.map(account =>
    isLndWalletProvider(account.provider) && account.category !== 'Internal Infrastructure'
      ? { ...account, category: 'Internal Infrastructure' }
      : account,
  );

  const ensure = (provider: string, category: string, placeholderId: number) => {
    const normalized = provider.trim().toLowerCase();
    if (result.some(account => account.provider.trim().toLowerCase() === normalized)) {
      return;
    }
    result.push(createPlaceholderAccount(provider, category, placeholderId));
  };

  ensure('Bisq', 'DEX', -1);
  ensure('Bisq2', 'DEX', -2);
  ensure(LND_WALLET_PROVIDER, 'Internal Infrastructure', 0);
  return result;
}


type APIKeyFormProfile = {
  sectionTitle: string;
  newTitle: string;
  keyLabel: string;
  keyPlaceholder: string;
  secretLabel: string | null;
  secretPlaceholder: string | null;
  createLabel: string;
  countLabel: string;
  itemTitleFallback: string;
  showName: boolean;
  showSecret: boolean;
  showPassphrase: boolean;
  helpText: string | null;
  emptyMessage: string;
};

function apiKeyFormProfile(provider: string): APIKeyFormProfile {
  if (isRobosatsProvider(provider)) {
    return {
      sectionTitle: 'Robot Token',
      newTitle: 'New Robot Token',
      keyLabel: 'Token',
      keyPlaceholder: 'Robot token',
      secretLabel: null,
      secretPlaceholder: null,
      createLabel: 'Create Robot Token',
      countLabel: 'Tokens',
      itemTitleFallback: 'Robot token',
      showName: false,
      showSecret: false,
      showPassphrase: false,
      helpText: 'Paste the robot token from your RoboSats coordinator. No other credentials are required.',
      emptyMessage: 'No robot tokens yet.',
    };
  }
  if (isHodlHodlProvider(provider)) {
    return {
      sectionTitle: 'API Credentials',
      newTitle: 'New API Credentials',
      keyLabel: 'API key',
      keyPlaceholder: 'HodlHodl API key',
      secretLabel: 'Signature key',
      secretPlaceholder: 'HodlHodl signature key',
      createLabel: 'Create API Credentials',
      countLabel: 'Credentials',
      itemTitleFallback: 'API credentials',
      showName: false,
      showSecret: true,
      showPassphrase: false,
      helpText: 'Store your HodlHodl API key and signature key from Account → API. Login details, TOTP, and passkeys are not required here.',
      emptyMessage: 'No API credentials yet.',
    };
  }
  return {
    sectionTitle: 'API Keys',
    newTitle: 'New API Key',
    keyLabel: 'API key',
    keyPlaceholder: 'API key',
    secretLabel: 'API secret',
    secretPlaceholder: 'API secret',
    createLabel: 'Create API Key',
    countLabel: 'API Keys',
    itemTitleFallback: 'API key',
    showName: true,
    showSecret: true,
    showPassphrase: true,
    helpText: null,
    emptyMessage: 'No API keys yet.',
  };
}

function apiKeyPayloadExtras(profile: APIKeyFormProfile, form: APIKeyFormState) {
  return {
    api_secret: profile.showSecret ? normalizePemInput(form.api_secret).value || null : null,
    passphrase: profile.showPassphrase ? form.passphrase || null : null,
  };
}


function paymentMethodMatchKey(value: string) {
  return value.toLowerCase().replace(/[^a-z0-9]/g, '');
}

function bisqPaymentMethodLabel(id: string) {
  const acronyms = new Set(['ACH', 'BLIK', 'F2F', 'IMPS', 'NEFT', 'PIX', 'SEPA', 'SWIFT', 'UPI']);
  return id.trim().split('_').filter(Boolean).map(word => (
    acronyms.has(word.toUpperCase())
      ? word.toUpperCase()
      : word.charAt(0).toUpperCase() + word.slice(1).toLowerCase()
  )).join(' ');
}

// Bisq exposes stable IDs while the local catalog uses display names, aliases, and regexes.
function catalogRowForBisqMethod(id: string, rows: PaymentMethodRow[]) {
  const key = paymentMethodMatchKey(id);
  const words = id.toLowerCase().split('_').filter(Boolean);
  const label = words.join(' ');
  const ranked = rows.map(row => {
    if ([row.name, ...row.alias_list].some(name => paymentMethodMatchKey(name) === key)) {
      return { row, score: 10_000 + row.name.length };
    }
    if (row.merge_regex) {
      try {
        if (new RegExp(row.merge_regex.replaceAll('(?i)', ''), 'i').test(label)) {
          return { row, score: 5_000 + row.name.length };
        }
      } catch {
        // The catalog editor surfaces bad regexes; exact/token matching can still succeed.
      }
    }
    const rowWords = row.name.toLowerCase().split(/[^a-z0-9]+/).filter(Boolean);
    const tokenMatch = rowWords.length > 0 && rowWords.every(word => words.includes(word));
    return { row, score: tokenMatch ? 1_000 + rowWords.length * 100 : 0 };
  });
  return ranked.sort((a, b) => b.score - a.score).find(candidate => candidate.score > 0)?.row;
}

function bisqFieldLabel(name: string) {
  if (name === 'paymentMethodId') return 'Payment method';
  if (name === 'iban') return 'IBAN';
  if (name === 'bic') return 'BIC';
  return name.replace(/([a-z0-9])([A-Z])/g, '$1 $2').replace(/^./, char => char.toUpperCase());
}

function cleanBisqTemplateValues(form: BisqPaymentAccountForm) {
  return Object.fromEntries(Object.entries(form.fields).map(([name, value]) => {
    if (name === 'paymentMethodId' || name === 'salt') return [name, value];
    // Daemon templates contain instructional values ("your username", "primary trading …").
    return [name, ''];
  }));
}

function findDetail(details: Record<string, string>, fieldName: string) {
  const wanted = paymentMethodMatchKey(fieldName);
  const entry = Object.entries(details).find(([key]) => paymentMethodMatchKey(key) === wanted);
  return entry?.[1]?.trim() ?? '';
}

function isCexAccount(account: TradingAccount) {
  return account.category === 'CEX';
}

type AccountHealthMessage = {
  message: string;
  healthy: boolean | null;
  keys?: TradingAccountKeyPermissionResult[];
};

function formatPermissionLabel(name: string) {
  return name
    .split('_')
    .map(part => part.charAt(0).toUpperCase() + part.slice(1))
    .join(' ');
}

type PermStatus = 'granted' | 'denied' | 'unsupported';

// Canonical CEX permission order — mirrors accounthealth.CanonicalCEXPermissions.
const CANONICAL_PERMISSIONS = ['fetch_deposit_address', 'spot_trading', 'read_balances', 'withdraw', 'hedge_positions'];

// Coerce a stored permission value to a tri-state status. Legacy rows stored
// booleans (true→granted, false→denied) before the tri-state schema existed.
function toPermStatus(value: string | boolean): PermStatus {
  if (typeof value === 'boolean') return value ? 'granted' : 'denied';
  if (value === 'granted' || value === 'denied' || value === 'unsupported') return value;
  return value ? 'granted' : 'denied';
}

const PERM_STYLES: Record<PermStatus, { cls: string; mark: string; title?: string }> = {
  granted: { cls: 'border-green/40 bg-green/10 text-green', mark: '✓' },
  denied: { cls: 'border-red/40 bg-red/10 text-red', mark: '✗' },
  unsupported: { cls: 'border-border bg-surface text-muted', mark: '—', title: 'Not reported by this exchange' },
};

function APIKeyPermissionChips({ permissions }: { permissions: Record<string, string | boolean> }) {
  const entries = Object.entries(permissions).sort(([left], [right]) => {
    const li = CANONICAL_PERMISSIONS.indexOf(left);
    const ri = CANONICAL_PERMISSIONS.indexOf(right);
    if (li !== -1 || ri !== -1) {
      return (li === -1 ? Infinity : li) - (ri === -1 ? Infinity : ri);
    }
    return left.localeCompare(right);
  });
  if (entries.length === 0) {
    return null;
  }
  return (
    <div className="flex flex-wrap gap-1">
      {entries.map(([name, value]) => {
        const style = PERM_STYLES[toPermStatus(value)];
        return (
          <span
            key={name}
            title={style.title}
            className={`rounded-full border px-1.5 py-0.5 text-[0.65rem] whitespace-nowrap ${style.cls}`}
          >
            {formatPermissionLabel(name)} {style.mark}
          </span>
        );
      })}
    </div>
  );
}

// Union of per-key permissions — mirrors AssessCEXPermissions (any grant wins).
function aggregateAPIKeyPermissions(apiKeys: TradingAccount['api_keys']): Record<string, PermStatus> {
  const combined: Record<string, PermStatus> = {};
  for (const permission of CANONICAL_PERMISSIONS) {
    let status: PermStatus = 'denied';
    let sawUnsupported = false;
    for (const key of apiKeys) {
      const raw = key.permissions?.[permission];
      if (raw === undefined || raw === null || raw === '') {
        continue;
      }
      const value = toPermStatus(raw);
      if (value === 'granted') {
        status = 'granted';
        break;
      }
      if (value === 'unsupported') {
        sawUnsupported = true;
      }
    }
    if (status !== 'granted' && sawUnsupported) {
      status = 'unsupported';
    }
    combined[permission] = status;
  }
  return combined;
}

function AggregatedPermissionsRow({ apiKeys }: { apiKeys: TradingAccount['api_keys'] }) {
  const aggregated = aggregateAPIKeyPermissions(apiKeys);
  return (
    <div data-testid="aggregated-cex-permissions" className="rounded border border-border bg-surface/40 px-2 py-1.5 flex flex-wrap items-center gap-1.5">
      <span className="text-[0.65rem] text-text whitespace-nowrap font-medium">
        Permissions · {apiKeys.length} {apiKeys.length === 1 ? 'key' : 'keys'}
      </span>
      <div className="flex flex-wrap gap-1">
        {CANONICAL_PERMISSIONS.map(name => {
          const style = PERM_STYLES[aggregated[name] ?? 'denied'];
          return (
            <span
              key={name}
              title={style.title}
              className={`rounded-full border px-1.5 py-0.5 text-[0.65rem] whitespace-nowrap ${style.cls}`}
            >
              {formatPermissionLabel(name)} {style.mark}
            </span>
          );
        })}
      </div>
    </div>
  );
}

function hasStoredAPIKeyPermissions(apiKeys: TradingAccount['api_keys']) {
  return apiKeys.some(key => key.permissions && Object.keys(key.permissions).length > 0);
}

function healthCheckDisplayMessage(
  message: string,
  keys: TradingAccountKeyPermissionResult[] | undefined,
  apiKeys: TradingAccount['api_keys'],
) {
  if (!keys?.length && !hasStoredAPIKeyPermissions(apiKeys)) {
    return message;
  }
  const validatedMarker = ' validated.';
  const markerIndex = message.indexOf(validatedMarker);
  if (markerIndex >= 0) {
    return message.slice(0, markerIndex + validatedMarker.length);
  }
  const keyDetailIndex = message.indexOf(' key "');
  if (keyDetailIndex >= 0) {
    return message.slice(0, keyDetailIndex);
  }
  return message;
}

function formatFileSize(bytes: number) {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

function truncateHash(sha256: string) {
  if (sha256.length <= 8) return sha256;
  return `${sha256.slice(0, 8)}…`;
}

function truncatePubkey(pubkey: string) {
  const trimmed = pubkey.trim();
  if (trimmed.length <= 16) return trimmed;
  return `${trimmed.slice(0, 8)}…${trimmed.slice(-8)}`;
}

function formatTokenAmount(value: number | undefined, digits = 8) {
  if (value == null || !Number.isFinite(value)) return '—';
  return value.toLocaleString(undefined, { maximumFractionDigits: digits });
}

function pickMainnetDepositAddress(addresses: CexDepositAddress[]) {
  if (!addresses.length) {
    return null;
  }
  const mainnetHints = ['bitcoin', 'btc', 'mainnet', 'onchain', 'on-chain'];
  for (const hint of mainnetHints) {
    const match = addresses.find(entry => {
      if (entry.asset.trim().toUpperCase() !== 'BTC') {
        return false;
      }
      const network = entry.network.trim().toLowerCase();
      const method = entry.method?.trim().toLowerCase() ?? '';
      return network.includes(hint) || method.includes(hint);
    });
    if (match) {
      return match;
    }
  }
  return addresses.find(entry => entry.asset.trim().toUpperCase() === 'BTC') ?? addresses[0];
}

function formatCexBalanceSummary(balances: CexBalancesResponse | null | undefined) {
  if (!balances) {
    return null;
  }
  const parts: string[] = [];
  if (balances.bitcoin) {
    parts.push(`BTC ${formatTokenAmount(balances.bitcoin.available)}`);
  }
  for (const entry of balances.fiat) {
    parts.push(`${entry.asset} ${formatTokenAmount(entry.available, 2)}`);
  }
  return parts.length > 0 ? parts.join(' · ') : null;
}

function cexSliceField(section: CexDataSectionKey): keyof CexAccountSlice {
  switch (section) {
    case 'cexDepositAddresses':
      return 'depositAddresses';
    case 'cexBalances':
      return 'balances';
    case 'cexHedging':
      return 'hedgePositions';
    case 'cexSpotTrades':
      return 'spotTrades';
    case 'cexWithdrawalAddresses':
      return 'withdrawalAddresses';
  }
}

async function fetchCexSectionData(section: CexDataSectionKey, accountId: number) {
  switch (section) {
    case 'cexDepositAddresses':
      return fetchCexDepositAddresses(accountId);
    case 'cexBalances':
      return fetchCexBalances(accountId);
    case 'cexHedging':
      return fetchCexHedgePositions(accountId);
    case 'cexSpotTrades':
      return fetchCexSpotTrades(accountId);
    case 'cexWithdrawalAddresses':
      return fetchCexWithdrawalAddresses(accountId);
  }
}

function renderCexSectionMessage(
  loading: boolean,
  error: string | null,
  emptyMessage: string,
  hasData: boolean,
  onRetry?: () => void,
) {
  return (
    <SectionState
      loading={loading}
      error={error}
      emptyMessage={emptyMessage}
      hasData={hasData}
      onRetry={onRetry}
    />
  );
}

function renderHedgePositionCard(position: CexHedgePosition, label: string) {
  return (
    <ResourceCard key={`${label}-${position.transaction_id}`} title={`${label} #${position.transaction_id}`}>
      <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
        <div><span className="text-text">Direction:</span> {position.direction}</div>
        <div><span className="text-text">Status:</span> {position.status}</div>
        {position.venue ? <div><span className="text-text">Venue:</span> {position.venue}</div> : null}
        {position.instrument ? <div><span className="text-text">Instrument:</span> {position.instrument}</div> : null}
        {position.size_btc != null ? <div><span className="text-text">Size:</span> {formatTokenAmount(position.size_btc)} BTC</div> : null}
        {position.fee != null ? <div><span className="text-text">Fee:</span> {formatTokenAmount(position.fee)}</div> : null}
        {position.opened_at ? <div><span className="text-text">Opened:</span> {formatDate(position.opened_at)}</div> : null}
        {position.closed_at ? <div><span className="text-text">Closed:</span> {formatDate(position.closed_at)}</div> : null}
      </div>
    </ResourceCard>
  );
}

function formatSats(sats: number | undefined) {
  const value = sats ?? 0;
  if (value >= 100_000_000) {
    return `${(value / 100_000_000).toFixed(8)} BTC`;
  }
  return `${value.toLocaleString()} sats`;
}

function channelHealthLabel(health: string) {
  switch (health) {
    case 'healthy':
      return 'Healthy';
    case 'inactive':
      return 'Inactive';
    case 'low_outbound':
      return 'Low outbound';
    default:
      return health;
  }
}

function channelHealthClass(health: string) {
  switch (health) {
    case 'healthy':
      return 'border-green/40 bg-green/10 text-green';
    case 'inactive':
      return 'border-red/40 bg-red/10 text-red';
    case 'low_outbound':
      return 'border-yellow/40 bg-yellow/10 text-yellow';
    default:
      return 'border-border bg-surface text-muted';
  }
}

function renderProviderSelectOptions(grouped: boolean, flatOptions: ProviderOption[], category?: string) {
  if (grouped) {
    return (
      <>
        <option value="" disabled hidden>
          Please select provider
        </option>
        {groupedCreatableProviders(category).map(group => (
          <optgroup key={group.category} label={group.category}>
            {group.providers.map(provider => (
              <option key={provider.value} value={provider.value}>
                {provider.label}
              </option>
            ))}
          </optgroup>
        ))}
      </>
    );
  }
  return flatOptions.map(option => {
    if (!option.value) {
      return (
        <option key="provider-placeholder" value="" disabled hidden>
          {option.label}
        </option>
      );
    }
    return (
      <option key={`${option.value}-${option.label}`} value={option.value}>
        {option.label}
      </option>
    );
  });
}

function HealthBadge({ account, compact = false }: { account: TradingAccount; compact?: boolean }) {
  const label = account.is_healthy ? 'Healthy' : 'Unhealthy';
  const cls = account.is_healthy
    ? 'border-green/40 bg-green/10 text-green'
    : 'border-red/40 bg-red/10 text-red';
  const sizeCls = compact ? 'px-1.5 py-0.5 text-[0.65rem]' : 'px-2 py-1 text-xs';
  return (
    <span
      className={`rounded-full border font-medium ${sizeCls} ${cls}`}
      title={`Last health check: ${formatDate(account.last_health_check)}`}
    >
      {label}
    </span>
  );
}

interface AccountFormState {
  provider: string;
  category: string;
  email: string;
  password: string;
  phone: string;
  payment_tag: string;
}

type CredentialField = keyof TradingAccountCredentialReveal;

interface BankAccountFormState {
  label: string;
  owner_name: string;
  currency: string;
  country: string;
  scheme: string;
  iban: string;
  bic: string;
  is_active: boolean;
}

type AccountSectionKey =
  | 'totp'
  | 'passkeys'
  | 'seeds'
  | 'apiKeys'
  | 'bisqPaymentMethods'
  | 'chatPaymentMethods'
  | 'catalogMethods'
  | 'bankAccounts'
  | 'lndBackup'
  | 'lightningManagement'
  | 'walletAddresses'
  | 'cexHedging'
  | 'cexSpotTrades'
  | 'cexWithdrawalAddresses'
  | 'cexFees';

function payloadForCatalogLink(
  row: PaymentMethodRow,
  accountId: number | null,
): PaymentMethodUpdatePayload {
  return {
    merge_regex: row.merge_regex,
    alias_list: row.alias_list ?? [],
    sources: row.sources ?? [],
    currencies: row.currencies ?? [],
    category: row.category,
    account_id: accountId,
    priority: row.priority,
  };
}

function CatalogMethodLinks({
  category,
  targetId,
  accountIsActive,
  catalogRows,
  onCatalogUpdated,
  onDeactivateAccount,
  compact = false,
}: {
  category: string;
  targetId: number;
  accountIsActive: boolean;
  catalogRows: PaymentMethodRow[];
  onCatalogUpdated: (rows: PaymentMethodRow[]) => void;
  onDeactivateAccount: () => Promise<void>;
  compact?: boolean;
}) {
  const eligible = useMemo(
    () => catalogRows.filter(row => row.category === category).sort((a, b) => a.name.localeCompare(b.name)),
    [catalogRows, category],
  );
  const [busyId, setBusyId] = useState<number | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [connections, setConnections] = useState<DexConnectionReport | null>(null);
  const [connectionsError, setConnectionsError] = useState<string | null>(null);
  const [connectionsLoading, setConnectionsLoading] = useState(false);
  const [openConnectionsId, setOpenConnectionsId] = useState<number | null>(null);

  const loadConnections = useCallback(async () => {
    setConnectionsLoading(true);
    setConnectionsError(null);
    try {
      setConnections(await fetchDexConnections());
    } catch (err) {
      setConnectionsError(err instanceof Error ? err.message : 'Failed to load DEX connections');
    } finally {
      setConnectionsLoading(false);
    }
  }, []);

  function toggleConnections(row: PaymentMethodRow) {
    const next = openConnectionsId === row.id ? null : row.id;
    setOpenConnectionsId(next);
    if (next !== null) void loadConnections();
  }

  async function setMethodLink(row: PaymentMethodRow, accountId: number | null) {
    if (busyId != null) return;
    setBusyId(row.id);
    setError(null);
    try {
      const res = await updatePaymentMethod(row.id, payloadForCatalogLink(row, accountId));
      onCatalogUpdated(res.payment_methods);
      const stillLinked = res.payment_methods.some(candidate => candidate.account_id === targetId);
      if (!stillLinked && accountIsActive) {
        await onDeactivateAccount();
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update catalog link');
    } finally {
      setBusyId(null);
    }
  }

  if (eligible.length === 0) {
    return (
      <p className={`text-[0.65rem] text-muted ${compact ? '' : 'px-1'}`}>
        No {category} catalog methods yet.
      </p>
    );
  }

  return (
    <div className={`grid gap-1.5 ${compact ? '' : 'px-1'}`}>
      <p className="text-[0.65rem] text-muted leading-relaxed">
        Only catalog methods in the {category} category are listed. Each method can be linked to one payment account.
      </p>
      <div className="grid gap-1">
        {eligible.map(row => {
          const otherId = row.account_id;
          const linkedElsewhere = otherId != null && otherId !== targetId;
          const linkedHere = otherId === targetId;
          const busy = busyId === row.id;
          const connectionsOpen = openConnectionsId === row.id;
          const methodConnections = connections?.methods.find(method => method.payment_method_id === row.id);
          const counts = connectionCounts(methodConnections);
          return (
            <div key={row.id} className="grid gap-1">
            <div
              className={`flex items-center gap-2 text-xs ${linkedElsewhere ? 'text-muted' : 'text-text'}`}
            >
              <span className="min-w-0 flex-1 truncate">{row.name}</span>
              {linkedElsewhere ? (
                <span className="shrink-0 text-[0.62rem] text-muted">linked elsewhere</span>
              ) : linkedHere ? (
                <>
                  {row.is_active ? (
                    <span className="shrink-0 text-[0.62rem] text-green">linked</span>
                  ) : (
                    <span className="shrink-0 text-[0.62rem] text-muted">linked</span>
                  )}
                  <button
                    type="button"
                    className={connectionsOpen ? compactPrimaryButtonCls : compactButtonCls}
                    aria-expanded={connectionsOpen}
                    onClick={() => toggleConnections(row)}
                    title="Show which DEXes can pay into this method"
                  >
                    DEX connections{methodConnections ? ` · ${counts.connected}/${counts.total}` : ''}
                    {counts.problems > 0 ? <span className="ml-1 text-red">!</span> : null}
                  </button>
                  <button
                    type="button"
                    className={compactButtonCls}
                    disabled={busyId != null}
                    onClick={() => void setMethodLink(row, null)}
                  >
                    {busy ? '…' : 'Unlink'}
                  </button>
                </>
              ) : (
                <button
                  type="button"
                  className={compactPrimaryButtonCls}
                  disabled={busyId != null}
                  onClick={() => void setMethodLink(row, targetId)}
                >
                  {busy ? '…' : 'Link'}
                </button>
              )}
            </div>
            {connectionsOpen && linkedHere ? (
              methodConnections ? (
                <DexConnectionsPanel
                  method={methodConnections}
                  venueErrors={connections?.errors ?? {}}
                  onChanged={loadConnections}
                />
              ) : connectionsLoading ? (
                <p className="text-[0.65rem] text-muted">Checking DEX connections…</p>
              ) : connectionsError ? (
                <p className="text-[0.65rem] text-red">{connectionsError}</p>
              ) : (
                <p className="text-[0.65rem] text-muted">
                  {row.is_active ? 'This method is not linked to an active account yet.' : 'Activate this method to connect it to DEXes.'}
                </p>
              )
            ) : null}
            </div>
          );
        })}
      </div>
      {error ? <p className="text-[0.65rem] text-red">{error}</p> : null}
    </div>
  );
}

type ChatTemplateDraft = {
  template: string;
  is_active: boolean;
};

type CexSectionSlice<T> = {
  loading: boolean;
  error: string | null;
  data: T | null;
};

type CexAccountSlice = {
  depositAddresses?: CexSectionSlice<CexDepositAddress[]>;
  balances?: CexSectionSlice<CexBalancesResponse>;
  hedgePositions?: CexSectionSlice<CexHedgePositionsResponse>;
  spotTrades?: CexSectionSlice<CexSpotTrade[]>;
  withdrawalAddresses?: CexSectionSlice<CexWithdrawalAddress[]>;
};

type CexCollapsibleSectionKey = 'cexHedging' | 'cexSpotTrades' | 'cexWithdrawalAddresses';
type CexDataSectionKey = CexCollapsibleSectionKey | 'cexDepositAddresses' | 'cexBalances';
type NewFormKey = 'totp' | 'passkeys' | 'seeds' | 'apiKeys' | 'bankAccounts';

interface TradingPanelUiState {
  expandedId: number | null;
  showNewAccountForm: boolean;
  newAccount: AccountFormState;
  newAccountAPIKey: APIKeyFormState;
  editingAccountId: number | null;
  editingAccount: AccountFormState;
  openSectionsByAccount: Record<number, Partial<Record<AccountSectionKey, boolean>>>;
  showNewFormByAccount: Record<number, Partial<Record<NewFormKey, boolean>>>;
  newTOTPByAccount: Record<number, TOTPFormState>;
  editingTOTPById: Record<number, TOTPFormState>;
  newPasskeyByAccount: Record<number, PasskeyFormState>;
  editingPasskeyById: Record<number, PasskeyFormState>;
  newSeedByAccount: Record<number, SeedFormState>;
  editingSeedById: Record<number, SeedFormState>;
  newAPIKeyByAccount: Record<number, APIKeyFormState>;
  editingAPIKeyById: Record<number, APIKeyFormState>;
  newBankAccountByAccount: Record<number, BankAccountFormState>;
  editingBankAccountById: Record<number, BankAccountFormState>;
  checkingHealthByAccount: Record<number, boolean>;
  healthMessageByAccount: Record<number, AccountHealthMessage>;
}

type TradingPanelUiAction = {
  type: 'UPDATE';
  update: (state: TradingPanelUiState) => TradingPanelUiState;
};

function resolveState<T>(value: SetStateAction<T>, previous: T): T {
  return typeof value === 'function' ? (value as (prev: T) => T)(previous) : value;
}

function tradingPanelUiReducer(state: TradingPanelUiState, action: TradingPanelUiAction): TradingPanelUiState {
  switch (action.type) {
    case 'UPDATE':
      return action.update(state);
  }
}

interface TOTPFormState {
  secret: string;
  is_active: boolean;
}

interface PasskeyFormState {
  credential_id: string;
  rp_id: string;
  private_key_pkcs8: string;
  user_handle: string;
  sign_count: string;
  is_active: boolean;
  last_used_at: string;
}

interface SeedFormState {
  seed_phrase: string;
  wallet_created_at: string;
}

interface APIKeyFormState {
  name: string;
  api_key: string;
  api_secret: string;
  passphrase: string;
  is_active: boolean;
}

function emptyAccountForm(): AccountFormState {
  return { provider: '', category: '', email: '', password: '', phone: '', payment_tag: '' };
}

function emptyBankAccountForm(): BankAccountFormState {
  return { label: '', owner_name: '', currency: 'EUR', country: 'DE', scheme: 'iban_bic', iban: '', bic: '', is_active: true };
}

function isBankAccount(account: TradingAccount) {
  return account.category === 'Bank';
}

function emptyAPIKeyForm(): APIKeyFormState {
  return { name: '', api_key: '', api_secret: '', passphrase: '', is_active: true };
}

interface OpenChannelFormState {
  nodePubkey: string;
  peerHost: string;
  localFundingAmountSat: string;
  pushSat: string;
  satPerVbyte: string;
  private: boolean;
}

function emptyOpenChannelForm(): OpenChannelFormState {
  return {
    nodePubkey: '',
    peerHost: '',
    localFundingAmountSat: '100000',
    pushSat: '0',
    // Leaving the manual fee rate blank lets the backend request the default
    // three-block confirmation target instead of pinning a stale fee rate.
    satPerVbyte: '',
    private: false,
  };
}

function APIKeyDraftFields({
  value,
  onChange,
  provider,
}: {
  value: APIKeyFormState;
  onChange: (next: APIKeyFormState) => void;
  provider: string;
}) {
  const profile = apiKeyFormProfile(provider);

  return (
    <div className="grid gap-2 rounded-md border border-border bg-surface p-2">
      <div className="text-xs font-semibold text-text">{profile.sectionTitle}</div>
      {profile.helpText ? (
        <p className="text-[0.65rem] text-muted leading-relaxed">{profile.helpText}</p>
      ) : null}
      <div className="grid gap-1.5 md:grid-cols-2">
        {profile.showName ? (
          <label className="grid gap-1 text-xs text-muted">
            <span>Name</span>
            <input
              className={compactInputCls}
              value={value.name}
              onChange={e => onChange({ ...value, name: e.target.value })}
              placeholder="Optional label"
            />
          </label>
        ) : null}
        <label className="grid gap-1 text-xs text-muted md:col-span-2">
          <span>{profile.keyLabel}</span>
          <textarea
            className={textareaCls}
            value={value.api_key}
            onChange={e => onChange({ ...value, api_key: e.target.value })}
            placeholder={profile.keyPlaceholder}
          />
        </label>
        {profile.showSecret ? (
          <label className="grid gap-1 text-xs text-muted md:col-span-2">
            <span>{profile.secretLabel}</span>
            <textarea
              className={textareaCls}
              value={value.api_secret}
              onChange={e => onChange({ ...value, api_secret: e.target.value })}
              placeholder={profile.secretPlaceholder ?? undefined}
            />
          </label>
        ) : null}
        {profile.showPassphrase ? (
          <label className="grid gap-1 text-xs text-muted md:col-span-2">
            <span>Passphrase</span>
            <input
              className={compactInputCls}
              value={value.passphrase}
              onChange={e => onChange({ ...value, passphrase: e.target.value })}
              placeholder="Optional passphrase"
            />
          </label>
        ) : null}
        <label className={`flex items-center gap-2 text-xs text-muted ${!profile.showName ? 'md:col-span-2' : ''}`}>
          <input
            type="checkbox"
            checked={value.is_active}
            onChange={e => onChange({ ...value, is_active: e.target.checked })}
          />
          Active
        </label>
      </div>
    </div>
  );
}

function AccountEditor({
  value,
  onChange,
  onSubmit,
  onCancel,
  submitLabel,
  compact = false,
  submitDisabled = false,
  showContactFields = true,
  showWalletPasswordOnly = false,
  groupedProviders = false,
  freeFormProvider = false,
  providerCategory,
  extraContent,
}: {
  value: AccountFormState;
  onChange: (next: AccountFormState) => void;
  onSubmit: () => void;
  onCancel?: () => void;
  submitLabel: string;
  compact?: boolean;
  submitDisabled?: boolean;
  showContactFields?: boolean;
  showWalletPasswordOnly?: boolean;
  groupedProviders?: boolean;
  freeFormProvider?: boolean;
  providerCategory?: string;
  extraContent?: ReactNode;
}) {
  const options = useMemo(
    () => providerOptionsForValue(value.provider, providerCategory),
    [value.provider, providerCategory],
  );
  const fieldCls = compact
    ? 'w-full rounded-md border border-border bg-bg px-2 py-1.5 text-xs text-text outline-none focus:border-accent'
    : inputCls;
  const labelCls = compact ? 'grid min-w-0 gap-1 text-xs text-muted' : 'grid gap-1 text-sm text-muted';
  const emailError = showContactFields ? emailFormatError(value.email) : null;
  const effectiveSubmitDisabled = submitDisabled || Boolean(emailError);
  const submitCls = effectiveSubmitDisabled
    ? `${primaryButtonCls} cursor-not-allowed opacity-50`
    : primaryButtonCls;

  if (compact) {
    return (
      <div className="grid gap-2">
        <div className={`grid items-end gap-2 ${showContactFields ? 'md:grid-cols-[minmax(9rem,1.1fr)_minmax(9rem,1fr)_minmax(8rem,1fr)_minmax(7rem,0.8fr)_minmax(7rem,0.8fr)_auto]' : showWalletPasswordOnly ? 'md:grid-cols-[minmax(9rem,1.1fr)_minmax(9rem,1fr)_auto]' : 'md:grid-cols-[minmax(9rem,1.1fr)_auto]'}`}>
          <label className={labelCls}>
            <span>Provider</span>
            {freeFormProvider ? (
              <input
                className={fieldCls}
                value={value.provider}
                onChange={e => onChange({ ...value, provider: e.target.value })}
                placeholder="Bank name (e.g. N26, Sparkasse)"
              />
            ) : (
              <select
                className={fieldCls}
                value={value.provider}
                onChange={e => onChange({ ...value, provider: e.target.value })}
              >
                {renderProviderSelectOptions(groupedProviders, options, providerCategory)}
              </select>
            )}
          </label>
          {showContactFields ? (
            <>
              <label className={labelCls}>
                <span>Email</span>
                <input
                  className={fieldCls}
                  value={value.email}
                  onChange={e => onChange({ ...value, email: e.target.value })}
                  placeholder="Optional"
                />
                {emailError ? <span className="text-[0.65rem] text-red">{emailError}</span> : null}
              </label>
              <label className={labelCls}>
                <span>Password</span>
                <input
                  className={fieldCls}
                  type="password"
                  value={value.password}
                  onChange={e => onChange({ ...value, password: e.target.value })}
                  placeholder="Optional"
                />
              </label>
              <label className={labelCls}>
                <span>Phone</span>
                <input
                  className={fieldCls}
                  value={value.phone}
                  onChange={e => onChange({ ...value, phone: e.target.value })}
                placeholder="Optional"
              />
              </label>
              <label className={labelCls}>
                <span>Payment Tag</span>
                <input
                  className={fieldCls}
                  value={value.payment_tag}
                  onChange={e => onChange({ ...value, payment_tag: e.target.value })}
                  placeholder="e.g. revtag or Wise tag"
                />
              </label>
            </>
          ) : null}
          {!showContactFields && showWalletPasswordOnly ? (
            <label className={labelCls}>
              <span>Wallet password</span>
              <input
                className={fieldCls}
                type="password"
                value={value.password}
                onChange={e => onChange({ ...value, password: e.target.value })}
                placeholder="Required for LND"
              />
            </label>
          ) : null}
          <div className="flex gap-1">
            {onCancel ? (
              <button type="button" className={compactButtonCls} onClick={onCancel}>
                Cancel
              </button>
            ) : null}
            <button type="button" className={submitCls} disabled={effectiveSubmitDisabled} onClick={onSubmit}>
              {submitLabel}
            </button>
          </div>
        </div>
        {extraContent}
      </div>
    );
  }

  return (
    <div className="grid gap-3 md:grid-cols-4">
      <label className={labelCls}>
        <span>Provider</span>
        {freeFormProvider ? (
          <input
            className={fieldCls}
            value={value.provider}
            onChange={e => onChange({ ...value, provider: e.target.value })}
            placeholder="Bank name (e.g. N26, Sparkasse)"
          />
        ) : (
          <select
            className={fieldCls}
            value={value.provider}
            onChange={e => onChange({ ...value, provider: e.target.value })}
          >
            {renderProviderSelectOptions(groupedProviders, options, providerCategory)}
          </select>
        )}
      </label>
      {showContactFields ? (
        <>
          <label className={labelCls}>
            <span>Email</span>
            <input
              className={fieldCls}
              value={value.email}
              onChange={e => onChange({ ...value, email: e.target.value })}
              placeholder="Optional"
            />
            {emailError ? <span className="text-[0.65rem] text-red">{emailError}</span> : null}
          </label>
          <label className={labelCls}>
            <span>Password</span>
            <input
              className={fieldCls}
              type="password"
              value={value.password}
              onChange={e => onChange({ ...value, password: e.target.value })}
              placeholder="Optional"
            />
          </label>
      <label className={labelCls}>
        <span>Phone</span>
            <input
              className={fieldCls}
              value={value.phone}
              onChange={e => onChange({ ...value, phone: e.target.value })}
          placeholder="Optional"
        />
      </label>
      <label className={labelCls}>
        <span>Payment Tag</span>
        <input
          className={fieldCls}
          value={value.payment_tag}
          onChange={e => onChange({ ...value, payment_tag: e.target.value })}
          placeholder="e.g. revtag or Wise tag"
        />
      </label>
        </>
      ) : null}
      {!showContactFields && showWalletPasswordOnly ? (
        <label className={labelCls}>
          <span>Wallet password</span>
          <input
            className={fieldCls}
            type="password"
            value={value.password}
            onChange={e => onChange({ ...value, password: e.target.value })}
            placeholder="Required for LND"
          />
        </label>
      ) : null}
      {extraContent ? <div className="md:col-span-4">{extraContent}</div> : null}
      <div className={`${showContactFields || showWalletPasswordOnly ? 'md:col-span-4' : 'md:col-span-1'} flex justify-end gap-1`}>
        {onCancel ? (
          <button type="button" className={buttonCls} onClick={onCancel}>
            Cancel
          </button>
        ) : null}
        <button type="button" className={submitCls} disabled={effectiveSubmitDisabled} onClick={onSubmit}>
          {submitLabel}
        </button>
      </div>
    </div>
  );
}

function BackupField({
  title,
  meta,
  children,
}: {
  title: string;
  meta?: string;
  children: ReactNode;
}) {
  return (
    <div className="rounded border border-border bg-bg px-2 py-1.5 grid gap-1">
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium text-text">{title}</span>
        {meta ? <span className="text-[0.65rem] text-muted">{meta}</span> : null}
      </div>
      {children}
    </div>
  );
}

function SecretItem({
  title,
  meta,
  summary,
  footer,
  children,
  actions,
  forceOpen = false,
  flat = false,
}: {
  title: string;
  meta?: string;
  summary?: string;
  footer?: ReactNode;
  children: ReactNode;
  actions?: ReactNode;
  forceOpen?: boolean;
  flat?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const isOpen = forceOpen || open;
  return (
    <div className={flat ? "border-b border-border last:border-b-0" : "rounded border border-border bg-bg"}>
      <div className="flex items-center gap-1.5 px-2 py-1">
        <button
          type="button"
          className="flex min-w-0 flex-1 items-center gap-1.5 text-left"
          onClick={() => setOpen(prev => !prev)}
        >
          <span className="shrink-0 text-[0.55rem] text-muted">{isOpen ? '▼' : '▶'}</span>
          <span className="truncate text-xs font-medium text-text">{title}</span>
          {meta ? <span className="hidden truncate text-[0.65rem] text-muted sm:inline">{meta}</span> : null}
        </button>
        {actions ? <div className="flex shrink-0 gap-1">{actions}</div> : null}
      </div>
      {!isOpen && summary ? (
        <div className="border-t border-border px-2 py-1 text-[0.65rem] text-muted truncate">{summary}</div>
      ) : null}
      {footer ? <div className="border-t border-border px-2 py-1.5">{footer}</div> : null}
      {isOpen ? <div className="border-t border-border px-2 py-1.5 grid gap-1.5">{children}</div> : null}
    </div>
  );
}

function SecretRevealValue({
  label,
  value,
  visible,
  onToggle,
  disabled,
  revealLabel,
}: {
  label?: string;
  value: string | null | undefined;
  visible: boolean;
  onToggle: () => void;
  disabled: boolean;
  revealLabel: string;
}) {
  const actionLabel = visible ? `Hide ${revealLabel}` : `Show ${revealLabel}`;
  return (
    <div className="min-w-0">
      {label ? <div className="mb-0.5 text-muted">{label}</div> : null}
      <div className="relative min-w-0">
        <button
          type="button"
          className="absolute left-0 top-1/2 inline-flex h-7 w-7 -translate-y-1/2 items-center justify-center rounded-md border border-border bg-bg text-sm text-muted transition hover:bg-surface hover:text-text disabled:cursor-wait disabled:opacity-50"
          aria-label={actionLabel}
          title={actionLabel}
          onClick={onToggle}
          disabled={disabled}
        >
          👁
        </button>
        <code className="block min-h-7 break-all py-1 pl-9 font-mono text-text">
          {visible ? value || '—' : '••••••••'}
        </code>
      </div>
    </div>
  );
}

function ResourceCard({
  title,
  meta,
  children,
}: {
  title: string;
  meta?: string;
  children: ReactNode;
}) {
  return (
    <div className="rounded-md border border-border bg-bg p-2">
      <div className="mb-1.5 flex items-center justify-between gap-2">
        <div className="min-w-0">
          <div className="text-xs font-semibold text-text">{title}</div>
          {meta ? <div className="text-[0.65rem] text-muted">{meta}</div> : null}
        </div>
      </div>
      {children}
    </div>
  );
}

type AccountsSubview = 'payment' | 'trading' | 'communication';

type AccountGroup = {
  category: string;
  accounts: TradingAccount[];
};

type AccountSummaryViewModel = {
  providerName: string;
  category: string;
  createdLabel: string;
  updatedLabel: string;
  capabilityBadges: string[];
  /** True when at least one payment_methods row links to this account. */
  catalogLinked: boolean;
};

function buildAccountSummaryViewModel(
  account: TradingAccount,
  catalogRows: PaymentMethodRow[] = [],
): AccountSummaryViewModel {
  const capabilityBadges: string[] = [];
  const localWallet = isLocalWalletProvider(account.provider);
  const dexIdentity = showDexIdentitySections(account.provider);
  const backupItems = Number(Boolean(account.password)) + Number(Boolean(account.seeds[0])) + Number(Boolean(account.lnd_channel_backup));
  const catalogLinked = catalogRows.some(row => row.account_id === account.id);

  if (dexIdentity && account.totp_secrets.length > 0) {
    capabilityBadges.push(`${account.totp_secrets.length} TOTP`);
  }
  if (dexIdentity && account.passkey_credentials.length > 0) {
    capabilityBadges.push(`${account.passkey_credentials.length} Passkeys`);
  }
  if (dexIdentity && !isBankAccount(account) && account.category !== 'Fiat Transmitter' && account.seeds.length > 0) {
    capabilityBadges.push(`${account.seeds.length} Seeds`);
  }
  if (!localWallet && !isBankAccount(account) && account.category !== 'Fiat Transmitter' && account.api_keys.length > 0) {
    capabilityBadges.push(`${account.api_keys.length} ${apiKeyFormProfile(account.provider).countLabel}`);
  }
  if (isBisqProvider(account.provider) && account.account_file_backup) {
    capabilityBadges.push('Account file');
  }
  if (isLndWalletProvider(account.provider) && backupItems > 0) {
    capabilityBadges.push('Backup');
  }
  if (account.bank_accounts.length > 0) {
    capabilityBadges.push(`${account.bank_accounts.length} Bank accounts`);
  }

  return {
    providerName: providerLabel(account.provider),
    category: account.category || 'Uncategorized',
    createdLabel: formatAccountHeaderDate(account.created_at),
    updatedLabel: formatAccountHeaderDate(account.updated_at),
    capabilityBadges,
    catalogLinked,
  };
}

function serviceVersionForAccount(account: TradingAccount, versions: ServiceVersions | null) {
  if (isBisq1Provider(account.provider)) return versions?.bisq1 || null;
  if (isBisq2Provider(account.provider)) return versions?.bisq2 || null;
  if (isLndWalletProvider(account.provider)) return versions?.lnd || null;
  return null;
}


function AccountsToolbar({
  activeTab,
  paymentAccountCount,
  tradingAccountCount,
  onSelectTab,
  showActions,
  showNewAccountForm,
  onToggleNewAccount,
  onRefresh,
}: {
  activeTab: AccountsSubview;
  paymentAccountCount: number;
  tradingAccountCount: number;
  onSelectTab: (tab: AccountsSubview) => void;
  showActions: boolean;
  showNewAccountForm: boolean;
  onToggleNewAccount: () => void;
  onRefresh: () => void;
}) {
  const activeLabel =
    activeTab === 'payment'
      ? `${paymentAccountCount} payment account${paymentAccountCount === 1 ? '' : 's'}`
      : activeTab === 'trading'
        ? `${tradingAccountCount} trading account${tradingAccountCount === 1 ? '' : 's'}`
        : 'Telegram gateway';

  return (
    <div className="flex flex-wrap items-center gap-2">
      <div className="min-w-0 mr-auto">
        <h3 className="text-[0.65rem] uppercase tracking-widest font-semibold text-muted">Trading Accounts</h3>
        <p className="mt-1 text-xs text-muted">{activeLabel}</p>
      </div>
      <AccountsSubtabBar
        activeTab={activeTab}
        paymentAccountCount={paymentAccountCount}
        tradingAccountCount={tradingAccountCount}
        onSelect={onSelectTab}
      />
      {showActions ? (
        <div className="flex flex-wrap gap-1.5">
          <button type="button" className={compactPrimaryButtonCls} onClick={onToggleNewAccount}>
            {showNewAccountForm ? 'Cancel' : 'Add Account'}
          </button>
          <button type="button" className={compactButtonCls} onClick={onRefresh}>
            Refresh
          </button>
        </div>
      ) : null}
    </div>
  );
}

function AccountsSubtabBar({
  activeTab,
  paymentAccountCount,
  tradingAccountCount,
  onSelect,
}: {
  activeTab: AccountsSubview;
  paymentAccountCount: number;
  tradingAccountCount: number;
  onSelect: (tab: AccountsSubview) => void;
}) {
  const tabs: Array<{ id: AccountsSubview; label: string; count: number | null }> = [
    { id: 'payment', label: 'Payments', count: paymentAccountCount },
    { id: 'trading', label: 'Trading', count: tradingAccountCount },
    { id: 'communication', label: 'Communication', count: 2 },
  ];

  return (
    <div className="flex shrink-0 gap-0.5 rounded-lg border border-border bg-bg p-0.5">
      {tabs.map(tab => {
        const active = activeTab === tab.id;
        return (
          <button
            key={tab.id}
            type="button"
            className={`min-w-0 rounded-md px-2 py-1 text-[0.7rem] font-medium transition ${
              active ? 'bg-accent/10 text-accent shadow-sm' : 'text-muted hover:bg-surface hover:text-text'
            }`}
            onClick={() => onSelect(tab.id)}
          >
            <span className="truncate">{tab.label}</span>
            {tab.count != null ? <span className="ml-1 text-[0.65rem] opacity-70">{tab.count}</span> : null}
          </button>
        );
      })}
    </div>
  );
}

function AccountSummaryCard({
  account,
  viewModel,
  selected,
  onSelect,
  paymentPriority,
  serviceVersion,
  onDragStart,
  onDrop,
}: {
  account: TradingAccount;
  viewModel: AccountSummaryViewModel;
  selected: boolean;
  onSelect: () => void;
  paymentPriority?: number;
  serviceVersion?: string | null;
  onDragStart?: (event: DragEvent<HTMLButtonElement>) => void;
  onDrop?: (event: DragEvent<HTMLButtonElement>) => void;
}) {
  const isPaymentAccount = isPaymentCategory(account.category || 'Uncategorized');
  // Unlinked payment accounts cannot be active; show Unlinked where the priority pill sits.
  const showUnlinkedPill = isPaymentAccount && !viewModel.catalogLinked;
  const showPriorityPill = paymentPriority != null && !showUnlinkedPill;
  const canReorder = showPriorityPill;
  const effectivelyActive = isPaymentAccount
    ? Boolean(account.is_active && viewModel.catalogLinked)
    : Boolean(account.is_active);

  return (
    <button
      type="button"
      data-testid={`account-summary-card-${account.id}`}
      draggable={canReorder}
      title={canReorder ? 'Drag to reorder payment account' : undefined}
      className={`w-full rounded-lg border p-3 text-left transition ${
        !effectivelyActive
          ? selected
            ? 'border-border bg-surface text-muted shadow-sm'
            : 'border-border/70 bg-surface/50 text-muted hover:border-border hover:bg-surface/70'
          : selected
            ? 'border-accent bg-accent/5 shadow-sm'
            : 'border-border bg-bg hover:border-accent/40 hover:bg-surface'
      }`}
      onClick={onSelect}
      onDragStart={onDragStart}
      onDragOver={canReorder ? event => event.preventDefault() : undefined}
      onDrop={onDrop}
    >
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0">
          <div className={`truncate text-sm font-semibold ${effectivelyActive ? 'text-text' : 'text-muted'}`}>
            {viewModel.providerName}
          </div>
          <div className="mt-1 text-[0.68rem] text-muted">{viewModel.category}</div>
          {selected && serviceVersion ? <div className="mt-1 truncate font-mono text-[0.65rem] text-muted">{serviceVersion}</div> : null}
        </div>
        <div className="shrink-0">
          <div className="flex items-center gap-1.5">
            {showUnlinkedPill ? (
              <span className="rounded-full border border-red/40 bg-red/10 px-1.5 py-0.5 text-[0.65rem] font-semibold text-red">
                Unlinked
              </span>
            ) : showPriorityPill ? (
              <span className="rounded-full border border-accent/40 bg-accent/10 px-1.5 py-0.5 text-[0.65rem] font-semibold text-accent" aria-label={`Priority ${paymentPriority}`}>
                {paymentPriority}
              </span>
            ) : null}
            {!isPaymentAccount ? <HealthBadge account={account} compact /> : null}
          </div>
        </div>
      </div>
      <div className="mt-2 flex flex-wrap gap-1">
        <span
          className={`rounded-full border px-1.5 py-0.5 text-[0.65rem] font-medium ${
            effectivelyActive
              ? 'border-green/40 bg-green/10 text-green'
              : 'border-border bg-surface text-muted'
          }`}
        >
          {effectivelyActive ? 'Active' : 'Inactive'}
        </span>
        {viewModel.catalogLinked ? (
          <span className="rounded-full border border-green/40 bg-green/10 px-1.5 py-0.5 text-[0.65rem] font-medium text-green">
            Linked
          </span>
        ) : null}
        {viewModel.capabilityBadges.map(badge => (
          <span key={badge} className="rounded-full border border-border px-1.5 py-0.5 text-[0.65rem] text-muted">
            {badge}
          </span>
        ))}
      </div>
    </button>
  );
}

function AccountsList({
  groups,
  selectedAccountId,
  onSelectAccount,
  onReorderPaymentAccounts,
  serviceVersions,
  showCategoryDividers = true,
  paymentCatalogRows = [],
}: {
  groups: AccountGroup[];
  selectedAccountId: number | null;
  onSelectAccount: (accountId: number) => void;
  onReorderPaymentAccounts?: (fromAccountId: number, toAccountId: number) => void;
  serviceVersions?: ServiceVersions | null;
  showCategoryDividers?: boolean;
  paymentCatalogRows?: PaymentMethodRow[];
}) {
  return (
    <div data-testid="accounts-list" className="grid content-start gap-3">
      {groups.map(group => (
        <section key={group.category} className="grid gap-2">
          {showCategoryDividers ? (
            <div className="flex items-center justify-between gap-2">
              <div className="text-[0.6rem] font-semibold uppercase tracking-[0.18em] text-muted">{group.category}</div>
              <div className="h-px flex-1 bg-border" />
            </div>
          ) : null}
          <div className="grid gap-2">
            {group.accounts.map(account => (
              <AccountSummaryCard
                key={account.id}
                account={account}
                viewModel={buildAccountSummaryViewModel(account, paymentCatalogRows)}
                selected={selectedAccountId === account.id}
                onSelect={() => onSelectAccount(account.id)}
                serviceVersion={serviceVersionForAccount(account, serviceVersions ?? null)}
                paymentPriority={showCategoryDividers ? undefined : account.payment_priority || undefined}
                onDragStart={showCategoryDividers ? undefined : event => {
                  event.dataTransfer.effectAllowed = 'move';
                  event.dataTransfer.setData('text/plain', String(account.id));
                }}
                onDrop={showCategoryDividers ? undefined : event => {
                  event.preventDefault();
                  const fromAccountId = Number(event.dataTransfer.getData('text/plain'));
                  if (Number.isInteger(fromAccountId) && fromAccountId !== account.id) {
                    onReorderPaymentAccounts?.(fromAccountId, account.id);
                  }
                }}
              />
            ))}
          </div>
        </section>
      ))}
    </div>
  );
}

function providerInitials(name: string) {
  const words = name.split(/[\s_-]+/).filter(Boolean);
  if (words.length === 0) return '?';
  if (words.length === 1) return words[0].slice(0, 2).toUpperCase();
  return (words[0][0] + words[1][0]).toUpperCase();
}

const detailHeaderTints: Record<string, string> = {
  payment: 'from-green/15 via-green/5 to-transparent',
  dex: 'from-purple/15 via-purple/5 to-transparent',
  cex: 'from-amber-500/15 via-amber-500/5 to-transparent',
  wallet: 'from-blue/15 via-blue/5 to-transparent',
};

function AccountDetailPane({
  account,
  summaryView,
  tabs,
  editor,
  healthMessage,
  onDismissHealthMessage,
  onToggleActive,
  onHealthCheck,
  checkingHealth,
  onEdit,
  canEdit,
  onDelete,
  canDelete,
}: {
  account: TradingAccount;
  summaryView: AccountSummaryViewModel;
  tabs: DetailTab[];
  editor?: ReactNode;
  healthMessage?: AccountHealthMessage;
  onDismissHealthMessage?: () => void;
  onToggleActive: () => void;
  onHealthCheck?: () => void;
  checkingHealth?: boolean;
  onEdit?: () => void;
  canEdit?: boolean;
  onDelete?: () => void;
  canDelete?: boolean;
}) {
  const [activeTabId, setActiveTabId] = useState(tabs[0]?.id ?? 'overview');
  const [actionsMenuOpen, setActionsMenuOpen] = useState(false);
  const [confirmingDelete, setConfirmingDelete] = useState(false);
  const isPaymentAccount = isPaymentCategory(account.category || 'Uncategorized');
  const healthMessageHealthy = healthMessage?.healthy === true;
  // Only linked payment accounts may be active; unlinked ones display as inactive.
  const canBeActive = !isPaymentAccount || summaryView.catalogLinked;
  const effectivelyActive = Boolean(account.is_active && canBeActive);
  const canToggleActive = canBeActive || account.is_active;
  const family = isCexAccount(account)
    ? 'cex'
    : isLndWalletProvider(account.provider)
      ? 'wallet'
      : isPaymentAccount
        ? 'payment'
        : 'dex';
  const tint = detailHeaderTints[family];
  const activeTab = tabs.find(tab => tab.id === activeTabId) ?? tabs[0];

  return (
    <div data-testid="account-detail-pane" className="overflow-hidden rounded-xl border border-border bg-bg shadow-sm">
      <div className={`relative overflow-hidden border-b border-border bg-linear-to-r ${tint}`}>
        <div className="pointer-events-none absolute -right-8 -top-12 h-28 w-28 rounded-full bg-white/5 blur-2xl" />
        <div className="relative p-4 pb-3">
          <div className="flex flex-wrap items-start gap-3">
            <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg border border-border bg-surface text-sm font-bold text-accent">
              {providerInitials(summaryView.providerName)}
            </div>
            <div className="min-w-0">
              <h4 className="text-base font-semibold text-text">{summaryView.providerName}</h4>
              <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                <span className="rounded-full border border-border bg-surface px-2 py-0.5 text-[0.68rem] text-muted">
                  {summaryView.category}
                </span>
                {!isPaymentAccount ? <HealthBadge account={account} /> : null}
              </div>
            </div>
            <div className="ml-auto flex flex-wrap items-center gap-2">
              {isPaymentAccount || isCexAccount(account) ? (
                <>
                  <button
                    type="button"
                    role="switch"
                    aria-checked={effectivelyActive}
                    aria-label={`${effectivelyActive ? 'Deactivate' : 'Activate'} ${summaryView.providerName}`}
                    title={
                      isPaymentAccount && !summaryView.catalogLinked
                        ? 'Link a catalog method before activating this payment account'
                        : `${effectivelyActive ? 'Deactivate' : 'Activate'} ${isCexAccount(account) ? 'trading account' : 'payment method'}`
                    }
                    disabled={!canToggleActive}
                    className={`relative inline-flex h-6 w-11 items-center rounded-full border transition disabled:cursor-not-allowed disabled:opacity-50 ${effectivelyActive ? 'border-green/50 bg-green/20' : 'border-border bg-border/50'}`}
                    onClick={onToggleActive}
                  >
                    <span className={`inline-block h-4 w-4 rounded-full bg-text transition-transform ${effectivelyActive ? 'translate-x-6' : 'translate-x-1'}`} />
                  </button>
                  <span className={`text-xs font-medium ${effectivelyActive ? 'text-green' : 'text-muted'}`}>{effectivelyActive ? 'Active' : 'Inactive'}</span>
                </>
              ) : null}
              {onHealthCheck ? (
                <button
                  type="button"
                  className={compactPrimaryButtonCls}
                  disabled={checkingHealth}
                  onClick={onHealthCheck}
                >
                  {checkingHealth ? 'Checking…' : 'Healthcheck'}
                </button>
              ) : null}
              {canEdit && onEdit ? (
                <button type="button" className={compactButtonCls} onClick={onEdit}>
                  Edit
                </button>
              ) : null}
              {canDelete && onDelete ? (
                <div className="relative">
                  <button
                    type="button"
                    aria-label="More actions"
                    title="More actions"
                    className="inline-flex h-7 w-7 items-center justify-center rounded-md border border-border bg-bg text-muted transition hover:bg-surface hover:text-text"
                    onClick={() => setActionsMenuOpen(open => !open)}
                  >
                    <svg viewBox="0 0 24 24" fill="currentColor" className="h-4 w-4" aria-hidden="true">
                      <circle cx="5" cy="12" r="1.6" />
                      <circle cx="12" cy="12" r="1.6" />
                      <circle cx="19" cy="12" r="1.6" />
                    </svg>
                  </button>
                  {actionsMenuOpen ? (
                    <>
                      <button
                        type="button"
                        tabIndex={-1}
                        aria-hidden="true"
                        className="fixed inset-0 z-30 cursor-default"
                        onClick={() => {
                          setActionsMenuOpen(false);
                          setConfirmingDelete(false);
                        }}
                      />
                      <div className="absolute right-0 z-40 mt-1 w-48 rounded-lg border border-border bg-surface p-1 shadow-xl">
                        {confirmingDelete ? (
                          <div className="grid gap-1 p-1">
                            <p className="text-[0.65rem] leading-relaxed text-muted">
                              Delete this account permanently? This cannot be undone.
                            </p>
                            <button
                              type="button"
                              className="w-full rounded-md border border-red/40 bg-red/10 px-2 py-1 text-xs font-medium text-red transition hover:bg-red/20"
                              onClick={() => {
                                setActionsMenuOpen(false);
                                setConfirmingDelete(false);
                                onDelete();
                              }}
                            >
                              Confirm delete
                            </button>
                            <button
                              type="button"
                              className={`${compactButtonCls} w-full`}
                              onClick={() => setConfirmingDelete(false)}
                            >
                              Cancel
                            </button>
                          </div>
                        ) : (
                          <button
                            type="button"
                            className="w-full rounded-md px-2 py-1.5 text-left text-xs font-medium text-red transition hover:bg-red/10"
                            onClick={() => setConfirmingDelete(true)}
                          >
                            Delete account…
                          </button>
                        )}
                      </div>
                    </>
                  ) : null}
                </div>
              ) : null}
            </div>
          </div>
          <div className="mt-2 text-[0.68rem] text-muted">
            Created {summaryView.createdLabel} · Updated {summaryView.updatedLabel}
          </div>
        </div>
      </div>
      {!isPaymentAccount && healthMessage ? (
        <div
          className={`flex items-start gap-2 border-b border-border px-4 py-2 ${
            healthMessageHealthy ? 'bg-green/5' : 'bg-red/5'
          }`}
        >
          <p className={`min-w-0 flex-1 text-xs leading-relaxed ${healthMessageHealthy ? 'text-green' : 'text-red'}`}>
            {healthCheckDisplayMessage(healthMessage.message, healthMessage.keys, account.api_keys)}
          </p>
          {onDismissHealthMessage ? (
            <button
              type="button"
              className={`${compactButtonCls} shrink-0 px-1.5 ${healthMessageHealthy ? 'text-green' : 'text-red'}`}
              aria-label="Dismiss health check message"
              onClick={onDismissHealthMessage}
            >
              ✕
            </button>
          ) : null}
        </div>
      ) : null}
      {editor ? (
        <div className="border-b border-border bg-surface/40 p-3">{editor}</div>
      ) : (
        <>
          {tabs.length > 1 ? (
            <div className="border-b border-border px-3 pt-3">
              <DetailTabsBar tabs={tabs} activeId={activeTab.id} onSelect={setActiveTabId} />
            </div>
          ) : null}
          <div className="grid gap-2 p-3">{activeTab.content}</div>
        </>
      )}
    </div>
  );
}

export function TradingAccountsPanel() {
  const { filters } = useFilters();
  const cexPermissions = useOptionalCEXPermissions();
  const reloadCEXPermissions = cexPermissions?.reload;
  const [accounts, setAccounts] = useState<TradingAccount[]>([]);
  const [activeTab, setActiveTab] = useState<'payment' | 'trading' | 'communication'>(() => {
    if (typeof window !== 'undefined') {
      const stored = window.localStorage.getItem(TAB_STORAGE_KEY);
      if (stored === 'payment' || stored === 'trading' || stored === 'communication') return stored;
    }
    return 'payment';
  });
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [savingNotificationChannelsByAccount, setSavingNotificationChannelsByAccount] = useState<Record<number, boolean>>({});
  const [revealedCredentialsByAccount, setRevealedCredentialsByAccount] = useState<Record<number, TradingAccountCredentialReveal>>({});
  const [visibleCredentialFieldsByAccount, setVisibleCredentialFieldsByAccount] = useState<Record<number, Partial<Record<CredentialField, boolean>>>>({});
  const [revealingCredentialsByAccount, setRevealingCredentialsByAccount] = useState<Record<number, boolean>>({});
  const [revealedAccountSecretsByAccount, setRevealedAccountSecretsByAccount] = useState<Record<number, TradingAccount>>({});
  const [visibleAccountSecretsByAccount, setVisibleAccountSecretsByAccount] = useState<Record<number, Record<string, boolean>>>({});
  const [visibleChatTemplateVariables, setVisibleChatTemplateVariables] = useState<Record<string, boolean>>({});
  const [revealingChatTemplateVariablesByAccount, setRevealingChatTemplateVariablesByAccount] = useState<Record<number, boolean>>({});
  const [lndWalletStatus, setLndWalletStatus] = useState<LNDWalletStatus | null>(null);
  const [lndWalletLoading, setLndWalletLoading] = useState(false);
  const [lndWalletError, setLndWalletError] = useState<string | null>(null);
  const [lndWalletNotice, setLndWalletNotice] = useState<string | null>(null);
  const [lndWalletState, setLndWalletState] = useState<LNDWalletState | null>(null);
  const [serviceVersions, setServiceVersions] = useState<ServiceVersions | null>(null);
  const [lndWalletStateLoading, setLndWalletStateLoading] = useState(false);
  const [walletPassword, setWalletPassword] = useState('');
  const [walletPasswordConfirm, setWalletPasswordConfirm] = useState('');
  const [creatingWallet, setCreatingWallet] = useState(false);
  const [newAddressLabel, setNewAddressLabel] = useState('');
  const [creatingAddress, setCreatingAddress] = useState(false);
  const [openChannelForm, setOpenChannelForm] = useState<OpenChannelFormState>(emptyOpenChannelForm);
  const [lndChannelPresets, setLndChannelPresets] = useState<LNDChannelPreset[]>([]);
  const [selectedLndChannelPresetID, setSelectedLndChannelPresetID] = useState('');
  const [openingChannel, setOpeningChannel] = useState(false);
  const [closingChannelPoint, setClosingChannelPoint] = useState<string | null>(null);
  const [cexDataByAccount, setCexDataByAccount] = useState<Record<number, CexAccountSlice>>({});
  const [hedgeInstrumentErrorByExchange, setHedgeInstrumentErrorByExchange] = useState<Record<string, string | null>>({});
  // Bisq1 "Saved payment methods" section state. Loaded lazily when the section is first
  // opened (it needs the DEX stack, which may be down independently of the panel).
  const [bisqPmAccounts, setBisqPmAccounts] = useState<BisqPaymentAccount[]>([]);
  // Links from our payment methods to daemon accounts; drives the per-card badge.
  // null means the links could not be loaded, which must not hide the accounts.
  const [bisqPmMappings, setBisqPmMappings] = useState<BisqLink[] | null>([]);
  const [bisqSupportedMethods, setBisqSupportedMethods] = useState<BisqPaymentMethod[]>([]);
  const [bisqCatalogRows, setBisqCatalogRows] = useState<PaymentMethodRow[]>([]);
  const [paymentCatalogRows, setPaymentCatalogRows] = useState<PaymentMethodRow[]>([]);
  const [bisqSelectedMethodID, setBisqSelectedMethodID] = useState('');
  const [bisqAccountForm, setBisqAccountForm] = useState<BisqPaymentAccountForm | null>(null);
  const [bisqFormValues, setBisqFormValues] = useState<Record<string, string>>({});
  const [bisqFormStep, setBisqFormStep] = useState<'edit' | 'review'>('edit');
  const [bisqFormLoading, setBisqFormLoading] = useState(false);
  const bisqFormRequestID = useRef(0);
  const [bisqPmLoading, setBisqPmLoading] = useState(false);
  const [bisqPmError, setBisqPmError] = useState<string | null>(null);
  const [bisqPmLoaded, setBisqPmLoaded] = useState(false);
  const [bisqPmBusyKey, setBisqPmBusyKey] = useState<string | null>(null);
  const [bisqAccountFileDownloading, setBisqAccountFileDownloading] = useState<number | null>(null);
  const [bisqAccountFileError, setBisqAccountFileError] = useState<string | null>(null);
  const [chatPaymentMethods, setChatPaymentMethods] = useState<PaymentMethodRow[]>([]);
  const [chatTemplatesByMethod, setChatTemplatesByMethod] = useState<Record<number, PaymentMethodChatTemplate[]>>({});
  const [chatTemplateDrafts, setChatTemplateDrafts] = useState<Record<string, ChatTemplateDraft>>({});
  const [expandedChatTemplateMethodID, setExpandedChatTemplateMethodID] = useState<number | null>(null);
  const [chatTemplateEditingMethods, setChatTemplateEditingMethods] = useState<Record<number, boolean>>({});
  const [chatTemplateDirectionByMethod, setChatTemplateDirectionByMethod] = useState<Record<number, 'bid' | 'ask'>>({});
  const [chatPaymentMethodsLoading, setChatPaymentMethodsLoading] = useState(false);
  const [chatPaymentMethodsError, setChatPaymentMethodsError] = useState<string | null>(null);
  const [chatTemplateSavingMethodID, setChatTemplateSavingMethodID] = useState<string | null>(null);
  const chatTemplateTextareas = useRef<Record<string, HTMLTextAreaElement | null>>({});
  const [uiState, dispatchUi] = useReducer(tradingPanelUiReducer, undefined, () => ({
    expandedId: null,
    showNewAccountForm: false,
    newAccount: emptyAccountForm(),
    newAccountAPIKey: emptyAPIKeyForm(),
    editingAccountId: null,
    editingAccount: emptyAccountForm(),
    openSectionsByAccount: {},
    showNewFormByAccount: {},
    newTOTPByAccount: {},
    editingTOTPById: {},
    newPasskeyByAccount: {},
    editingPasskeyById: {},
    newSeedByAccount: {},
    editingSeedById: {},
    newAPIKeyByAccount: {},
    editingAPIKeyById: {},
    newBankAccountByAccount: {},
    editingBankAccountById: {},
    checkingHealthByAccount: {},
    healthMessageByAccount: {},
  }));
  const {
    expandedId,
    showNewAccountForm,
    newAccount,
    newAccountAPIKey,
    editingAccountId,
    editingAccount,
    openSectionsByAccount,
    showNewFormByAccount,
    newTOTPByAccount,
    editingTOTPById,
    newPasskeyByAccount,
    editingPasskeyById,
    newSeedByAccount,
    editingSeedById,
    newAPIKeyByAccount,
    editingAPIKeyById,
    newBankAccountByAccount,
    editingBankAccountById,
    checkingHealthByAccount,
    healthMessageByAccount,
  } = uiState;

  const [detailDrawerOpen, setDetailDrawerOpen] = useState(false);
  const setExpandedId = useCallback((value: SetStateAction<number | null>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, expandedId: resolveState(value, state.expandedId) }) });
  }, []);
  const setShowNewAccountForm = useCallback((value: SetStateAction<boolean>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, showNewAccountForm: resolveState(value, state.showNewAccountForm) }) });
  }, []);
  const setNewAccount = useCallback((value: SetStateAction<AccountFormState>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, newAccount: resolveState(value, state.newAccount) }) });
  }, []);
  const setNewAccountAPIKey = useCallback((value: SetStateAction<APIKeyFormState>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, newAccountAPIKey: resolveState(value, state.newAccountAPIKey) }) });
  }, []);
  const resetNewAccountForm = useCallback(() => {
    dispatchUi({
      type: 'UPDATE',
      update: state => ({
        ...state,
        newAccount: emptyAccountForm(),
        newAccountAPIKey: emptyAPIKeyForm(),
      }),
    });
  }, []);
  const setEditingAccountId = useCallback((value: SetStateAction<number | null>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, editingAccountId: resolveState(value, state.editingAccountId) }) });
  }, []);
  const setEditingAccount = useCallback((value: SetStateAction<AccountFormState>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, editingAccount: resolveState(value, state.editingAccount) }) });
  }, []);
  const openSection = useCallback((accountId: number, section: AccountSectionKey) => {
    dispatchUi({
      type: 'UPDATE',
      update: state => ({
        ...state,
        openSectionsByAccount: {
          ...state.openSectionsByAccount,
          [accountId]: { ...state.openSectionsByAccount[accountId], [section]: true },
        },
      }),
    });
  }, []);
  const toggleSection = useCallback((accountId: number, section: AccountSectionKey) => {
    dispatchUi({
      type: 'UPDATE',
      update: state => ({
        ...state,
        openSectionsByAccount: {
          ...state.openSectionsByAccount,
          [accountId]: {
            ...state.openSectionsByAccount[accountId],
            [section]: !state.openSectionsByAccount[accountId]?.[section],
          },
        },
      }),
    });
  }, []);
  const loadCexSection = useCallback(async (accountId: number, section: CexDataSectionKey) => {
    const field = cexSliceField(section);
    setCexDataByAccount(prev => ({
      ...prev,
      [accountId]: {
        ...prev[accountId],
        [field]: {
          loading: true,
          error: null,
          data: prev[accountId]?.[field]?.data ?? null,
        },
      },
    }));
    try {
      const data = await fetchCexSectionData(section, accountId);
      setCexDataByAccount(prev => ({
        ...prev,
        [accountId]: {
          ...prev[accountId],
          [field]: { loading: false, error: null, data },
        },
      }));
    } catch (err) {
      const message = err instanceof Error ? err.message : 'Failed to load CEX data';
      setCexDataByAccount(prev => ({
        ...prev,
        [accountId]: {
          ...prev[accountId],
          [field]: { loading: false, error: message, data: null },
        },
      }));
    }
  }, []);
  const toggleCexSection = useCallback((account: TradingAccount, section: CexCollapsibleSectionKey) => {
    const willOpen = !openSectionsByAccount[account.id]?.[section];
    toggleSection(account.id, section);
    if (willOpen) {
      void loadCexSection(account.id, section);
    }
  }, [loadCexSection, openSectionsByAccount, toggleSection]);
  const setShowNewForm = useCallback((accountId: number, section: NewFormKey, open: boolean) => {
    dispatchUi({
      type: 'UPDATE',
      update: state => ({
        ...state,
        showNewFormByAccount: {
          ...state.showNewFormByAccount,
          [accountId]: {
            ...state.showNewFormByAccount[accountId],
            [section]: open,
          },
        },
        openSectionsByAccount: open
          ? {
              ...state.openSectionsByAccount,
              [accountId]: { ...state.openSectionsByAccount[accountId], [section]: true },
            }
          : state.openSectionsByAccount,
      }),
    });
  }, []);
  const setNewTOTPByAccount = useCallback((value: SetStateAction<Record<number, TOTPFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, newTOTPByAccount: resolveState(value, state.newTOTPByAccount) }) });
  }, []);
  const setEditingTOTPById = useCallback((value: SetStateAction<Record<number, TOTPFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, editingTOTPById: resolveState(value, state.editingTOTPById) }) });
  }, []);
  const setNewPasskeyByAccount = useCallback((value: SetStateAction<Record<number, PasskeyFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, newPasskeyByAccount: resolveState(value, state.newPasskeyByAccount) }) });
  }, []);
  const setEditingPasskeyById = useCallback((value: SetStateAction<Record<number, PasskeyFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, editingPasskeyById: resolveState(value, state.editingPasskeyById) }) });
  }, []);
  const setNewSeedByAccount = useCallback((value: SetStateAction<Record<number, SeedFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, newSeedByAccount: resolveState(value, state.newSeedByAccount) }) });
  }, []);
  const setEditingSeedById = useCallback((value: SetStateAction<Record<number, SeedFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, editingSeedById: resolveState(value, state.editingSeedById) }) });
  }, []);
  const setNewAPIKeyByAccount = useCallback((value: SetStateAction<Record<number, APIKeyFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, newAPIKeyByAccount: resolveState(value, state.newAPIKeyByAccount) }) });
  }, []);
  const setEditingAPIKeyById = useCallback((value: SetStateAction<Record<number, APIKeyFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, editingAPIKeyById: resolveState(value, state.editingAPIKeyById) }) });
  }, []);
  const setNewBankAccountByAccount = useCallback((value: SetStateAction<Record<number, BankAccountFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, newBankAccountByAccount: resolveState(value, state.newBankAccountByAccount) }) });
  }, []);
  const setEditingBankAccountById = useCallback((value: SetStateAction<Record<number, BankAccountFormState>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, editingBankAccountById: resolveState(value, state.editingBankAccountById) }) });
  }, []);
  const setCheckingHealthByAccount = useCallback((value: SetStateAction<Record<number, boolean>>) => {
    dispatchUi({ type: 'UPDATE', update: state => ({ ...state, checkingHealthByAccount: resolveState(value, state.checkingHealthByAccount) }) });
  }, []);
  const dismissHealthMessage = useCallback((accountId: number) => {
    dispatchUi({
      type: 'UPDATE',
      update: state => {
        const next = { ...state.healthMessageByAccount };
        delete next[accountId];
        return { ...state, healthMessageByAccount: next };
      },
    });
  }, []);

  const groupedAccounts = useMemo(() => {
    const groups = new Map<string, TradingAccount[]>();
    for (const account of accounts) {
      const category = account.category || 'Uncategorized';
      groups.set(category, [...(groups.get(category) ?? []), account]);
    }
    return Array.from(groups.entries())
      .map(([category, groupAccounts]) => ({
        category,
        accounts: groupAccounts,
      }))
      .sort((a, b) => {
        const rankDelta = categoryRank(a.category) - categoryRank(b.category);
        return rankDelta || a.category.localeCompare(b.category);
      });
  }, [accounts]);

  const activeGroups = useMemo(
    () => {
      if (activeTab === 'payment') {
        const paymentAccounts = accounts
          .filter(account => isPaymentCategory(account.category || 'Uncategorized'))
          .sort((left, right) => left.payment_priority - right.payment_priority || left.provider.localeCompare(right.provider));
        return paymentAccounts.length > 0 ? [{ category: 'Payment accounts', accounts: paymentAccounts }] : [];
      }
      return groupedAccounts.filter(group => (TRADING_CATEGORIES as readonly string[]).includes(group.category));
    },
    [accounts, groupedAccounts, activeTab],
  );

  const paymentAccountCount = useMemo(
    () => groupedAccounts.reduce(
      (total, group) => total + (isPaymentCategory(group.category) ? group.accounts.length : 0),
      0,
    ),
    [groupedAccounts],
  );
  const activeAccounts = useMemo(
    () => activeGroups.flatMap(group => group.accounts),
    [activeGroups],
  );

  const tradingAccountCount = useMemo(
    () => groupedAccounts.reduce(
      (total, group) =>
        total + ((TRADING_CATEGORIES as readonly string[]).includes(group.category) ? group.accounts.length : 0),
      0,
    ),
    [groupedAccounts],
  );

  const applyPaymentCatalogRows = useCallback((rows: PaymentMethodRow[]) => {
    setPaymentCatalogRows(rows);
    setBisqCatalogRows(rows);
    setChatPaymentMethods(rows);
  }, []);

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [accountsResult, catalogResult] = await Promise.allSettled([
        fetchTradingAccounts(),
        fetchPaymentMethods(),
      ]);
      if (accountsResult.status !== 'fulfilled') {
        throw accountsResult.reason;
      }
      const next = withInfrastructureAccounts(accountsResult.value);
      setAccounts(next);
      setRevealedAccountSecretsByAccount({});
      setRevealedCredentialsByAccount({});
      setVisibleAccountSecretsByAccount({});
      setVisibleCredentialFieldsByAccount({});
      setVisibleChatTemplateVariables({});
      if (catalogResult.status === 'fulfilled') {
        applyPaymentCatalogRows(catalogResult.value.payment_methods);
      }
      setExpandedId(current => current != null && !next.some(account => account.id === current) ? null : current);
      dispatchUi({
        type: 'UPDATE',
        update: state => {
          const ids = new Set(next.map(account => account.id));
          const healthMessageByAccount = Object.fromEntries(
            Object.entries(state.healthMessageByAccount).filter(([id]) => ids.has(Number(id))),
          );
          return { ...state, healthMessageByAccount };
        },
      });
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to load trading accounts');
    } finally {
      setLoading(false);
    }
  }, [applyPaymentCatalogRows, setExpandedId]);

  useEffect(() => {
    void load();
  }, [load]);

  const reorderPaymentAccountList = useCallback(async (fromAccountId: number, toAccountId: number) => {
    const paymentAccounts = activeGroups.flatMap(group => group.accounts);
    const fromIndex = paymentAccounts.findIndex(account => account.id === fromAccountId);
    const toIndex = paymentAccounts.findIndex(account => account.id === toAccountId);
    if (fromIndex < 0 || toIndex < 0) return;
    const reordered = [...paymentAccounts];
    const [moved] = reordered.splice(fromIndex, 1);
    reordered.splice(toIndex, 0, moved);
    setAccounts(current => current.map(account => {
      const priority = reordered.findIndex(candidate => candidate.id === account.id);
      return priority >= 0 ? { ...account, payment_priority: priority + 1 } : account;
    }));
    try {
      await reorderPaymentAccounts(reordered.map(account => account.id));
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save payment account order');
      await load();
    }
  }, [activeGroups, load]);

  const loadBisqPaymentAccounts = useCallback(async () => {
    const [response, mappings] = await Promise.all([fetchBisqPaymentAccounts(), fetchBisqLinks()]);
    setBisqPmAccounts(response.payment_accounts);
    setBisqPmMappings(mappings);
  }, []);

  // Load the three independent sources needed by the creation flow: daemon accounts,
  // daemon-supported methods, and the local availability/link catalog.
  const loadBisqPaymentMethods = useCallback(async () => {
    setBisqPmLoading(true);
    setBisqPmError(null);
    try {
      const [bisq, supported, catalog, mappings] = await Promise.all([
        fetchBisqPaymentAccounts(),
        fetchBisqPaymentMethods(),
        fetchPaymentMethods(),
        fetchBisqLinks(),
      ]);
      setBisqPmAccounts(bisq.payment_accounts);
      setBisqPmMappings(mappings);
      setBisqSupportedMethods(supported.payment_methods);
      setBisqCatalogRows(catalog.payment_methods);
      setBisqPmLoaded(true);
    } catch (err) {
      setBisqPmError(err instanceof Error ? err.message : 'Failed to load bisq payment methods');
      setBisqPmLoaded(true);
    } finally {
      setBisqPmLoading(false);
    }
  }, []);

  const loadChatPaymentMethods = useCallback(async () => {
    setChatPaymentMethodsLoading(true);
    setChatPaymentMethodsError(null);
    try {
      const { payment_methods: methods } = await fetchPaymentMethods();
      const templates = await Promise.all(methods.map(async method => {
        const response = await fetchPaymentMethodChatTemplates(method.id);
        return [method.id, response.chat_templates] as const;
      }));
      setChatPaymentMethods(methods);
      setChatTemplatesByMethod(Object.fromEntries(templates));
      setChatTemplateDrafts({});
    } catch (err) {
      setChatPaymentMethodsError(err instanceof Error ? err.message : 'Failed to load chat payment methods');
    } finally {
      setChatPaymentMethodsLoading(false);
    }
  }, []);

  useEffect(() => {
    try {
      window.localStorage.setItem(TAB_STORAGE_KEY, activeTab);
    } catch {
      // ignore storage errors (private mode, quota, etc.)
    }
  }, [activeTab]);

  const selectedAccount = useMemo(
    () => accounts.find(account => account.id === expandedId) ?? null,
    [accounts, expandedId],
  );

  useEffect(() => {
    if (activeTab === 'communication' || loading) {
      return;
    }
    if (activeAccounts.length === 0) {
      if (expandedId != null) {
        setExpandedId(null);
      }
      return;
    }
    if (!activeAccounts.some(account => account.id === expandedId)) {
      setExpandedId(activeAccounts[0].id);
    }
  }, [activeAccounts, activeTab, expandedId, loading, setExpandedId]);

  const loadLndWalletStatus = useCallback(async () => {
    setLndWalletLoading(true);
    setLndWalletError(null);
    setLndWalletNotice(null);
    try {
      const status = await fetchLNDWalletStatus();
      // The taker-controller API serializes empty Go slices as null, but the type
      // (and every render path below) assumes arrays. Normalize so a wallet with
      // no channels/peers/addresses doesn't crash the panel.
      setLndWalletStatus(
        status
          ? {
              ...status,
              peers: status.peers ?? [],
              channels: status.channels ?? [],
              pending_channels: status.pending_channels ?? [],
              addresses: status.addresses ?? [],
            }
          : status,
      );
    } catch (err) {
      setLndWalletStatus(null);
      setLndWalletError(err instanceof Error ? err.message : 'Failed to load LND wallet status');
    } finally {
      setLndWalletLoading(false);
    }
  }, []);

  const loadLndWalletState = useCallback(async (): Promise<LNDWalletState | null> => {
    setLndWalletStateLoading(true);
    try {
      const state = await fetchLNDWalletState();
      setLndWalletState(state);
      return state;
    } catch {
      setLndWalletState(null);
      return null;
    } finally {
      setLndWalletStateLoading(false);
    }
  }, []);

  useEffect(() => {
    if (activeTab !== 'trading') return;
    void fetchServiceVersions().then(setServiceVersions).catch(() => setServiceVersions(null));
  }, [activeTab]);

  const handleOpenChannel = useCallback(async (mode: 'preset' | 'manual') => {
    setOpeningChannel(true);
    setLndWalletError(null);
    setLndWalletNotice(null);
    try {
      if (!/^[1-9]\d*$/.test(openChannelForm.satPerVbyte.trim())) {
        throw new Error('Enter a positive fee rate in whole sat/vB.');
      }
      const preset = mode === 'preset'
        ? lndChannelPresets.find(item => item.id === selectedLndChannelPresetID)
        : undefined;
      const hasExistingChannel = !!preset && [
        ...(lndWalletStatus?.channels ?? []).map(channel => channel.remote_pubkey),
        ...(lndWalletStatus?.pending_channels ?? []).map(channel => channel.remote_pubkey),
      ].some(pubkey => pubkey.toLowerCase() === preset.node_pubkey.toLowerCase());
      const confirmation = [
        `Open ${openChannelForm.localFundingAmountSat} sats to ${preset?.name ?? 'the manual peer'}?`,
        `Push amount: ${openChannelForm.pushSat || '0'} sats`,
        `Fee: ${openChannelForm.satPerVbyte} sat/vB`,
        `Visibility: ${openChannelForm.private ? 'private' : 'public'}`,
        'The channel will remain pending until its funding transaction confirms.',
        hasExistingChannel ? 'An open or pending channel already exists for this peer.' : '',
      ].filter(Boolean).join('\n');
      if (!window.confirm(confirmation)) return;
      const result = await openLNDChannel({
        preset_id: preset?.id,
        node_pubkey: preset ? undefined : openChannelForm.nodePubkey.trim(),
        peer_host: preset ? undefined : openChannelForm.peerHost.trim() || undefined,
        local_funding_amount_sat: Number(openChannelForm.localFundingAmountSat),
        push_sat: Number(openChannelForm.pushSat || 0),
        sat_per_vbyte: Number(openChannelForm.satPerVbyte),
        private: openChannelForm.private,
        allow_additional_channel: hasExistingChannel,
      });
      await loadLndWalletStatus();
      setLndWalletNotice(`Channel opening submitted and is pending confirmation. Funding tx: ${result.funding_txid || 'pending'}`);
    } catch (err) {
      setLndWalletError(err instanceof Error ? err.message : 'Failed to open channel');
    } finally {
      setOpeningChannel(false);
    }
  }, [loadLndWalletStatus, lndChannelPresets, lndWalletStatus, openChannelForm, selectedLndChannelPresetID]);

  const handleCloseChannel = useCallback(async (channelPoint: string, force: boolean) => {
    const label = force ? 'Force-close this channel?' : 'Cooperatively close this channel?';
    if (!window.confirm(label)) {
      return;
    }
    setClosingChannelPoint(channelPoint);
    setLndWalletError(null);
    setLndWalletNotice(null);
    try {
      const result = await closeLNDChannel({
        channel_point: channelPoint,
        force,
        sat_per_vbyte: 2,
      });
      await loadLndWalletStatus();
      setLndWalletNotice(`Channel close submitted. Closing tx: ${result.closing_txid || 'pending'}`);
    } catch (err) {
      setLndWalletError(err instanceof Error ? err.message : 'Failed to close channel');
    } finally {
      setClosingChannelPoint(null);
    }
  }, [loadLndWalletStatus]);

  useEffect(() => {
    if (!selectedAccount || !isLndWalletProvider(selectedAccount.provider)) {
      return;
    }
    void (async () => {
      const state = await loadLndWalletState();
      if (state?.client_ready) {
        await Promise.all([
          loadLndWalletStatus(),
          fetchLNDChannelPresets()
            .then(response => setLndChannelPresets(response.presets ?? []))
            .catch(() => setLndChannelPresets([])),
        ]);
      } else {
        setLndWalletStatus(null);
      }
    })();
  }, [selectedAccount, loadLndWalletState, loadLndWalletStatus]);

  useEffect(() => {
    if (!selectedAccount || !isCexAccount(selectedAccount)) {
      return;
    }
    void loadCexSection(selectedAccount.id, 'cexDepositAddresses');
    void loadCexSection(selectedAccount.id, 'cexBalances');
  }, [selectedAccount, loadCexSection]);

  const withReload = async (fn: () => Promise<void>) => {
    try {
      setError(null);
      await fn();
      setRevealedAccountSecretsByAccount({});
      setRevealedCredentialsByAccount({});
      setVisibleAccountSecretsByAccount({});
      setVisibleCredentialFieldsByAccount({});
      setVisibleChatTemplateVariables({});
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Trading accounts request failed');
    }
  };

  const setNotificationChannel = async (
    account: TradingAccount,
    channel: 'push' | 'email',
    enabled: boolean,
  ) => {
    const nextChannels = new Set(account.notification_channels ?? []);
    if (enabled) nextChannels.add(channel);
    else nextChannels.delete(channel);
    setSavingNotificationChannelsByAccount(prev => ({ ...prev, [account.id]: true }));
    try {
      setError(null);
      await updateAccount(account.id, {
        provider: account.provider,
        category: account.category,
        email: account.email ?? '',
        password: account.password ?? '',
        phone: account.phone ?? '',
        payment_tag: account.payment_tag ?? '',
        notification_channels: ['push', 'email'].filter(
          candidate => nextChannels.has(candidate as 'push' | 'email'),
        ) as Array<'push' | 'email'>,
      });
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save notification channels');
    } finally {
      setSavingNotificationChannelsByAccount(prev => ({ ...prev, [account.id]: false }));
    }
  };

  // Existing-account actions refresh only the saved daemon list, leaving any in-progress
  // creation form untouched.
  const runBisqAction = async (busyKey: string, fn: () => Promise<void>) => {
    setBisqPmBusyKey(busyKey);
      setBisqPmError(null);
    try {
      await fn();
      await loadBisqPaymentAccounts();
    } catch (err) {
      setBisqPmError(err instanceof Error ? err.message : 'Bisq payment request failed');
    } finally {
      setBisqPmBusyKey(null);
    }
  };

  const resetBisqCreateForm = () => {
    bisqFormRequestID.current += 1;
    setBisqSelectedMethodID('');
    setBisqAccountForm(null);
    setBisqFormValues({});
    setBisqFormStep('edit');
    setBisqFormLoading(false);
  };

  const handleBisqMethodSelection = async (methodID: string) => {
    const requestID = bisqFormRequestID.current + 1;
    bisqFormRequestID.current = requestID;
    setBisqSelectedMethodID(methodID);
    setBisqAccountForm(null);
    setBisqFormValues({});
    setBisqFormStep('edit');
    setBisqPmError(null);
    if (!methodID) {
      setBisqFormLoading(false);
      return;
    }

    setBisqFormLoading(true);
    try {
      const form = await fetchBisqPaymentAccountForm(methodID);
      if (requestID !== bisqFormRequestID.current) return;
      setBisqAccountForm(form);
      if (!form.supported) {
        setBisqFormValues({});
        return;
      }

      const values = cleanBisqTemplateValues(form);
      // Make the daemon form usable immediately. Local secret reads below are best-effort
      // prefills and must never prevent manual entry.
      setBisqFormValues({ ...values });
      const catalogRow = catalogRowForBisqMethod(methodID, bisqCatalogRows);
      const linkedAccount = catalogRow?.account_id == null
        ? undefined
        : accounts.find(candidate => candidate.id === catalogRow.account_id);
      const selectedFiat = filters.fiat.toUpperCase();
      const bank = linkedAccount?.bank_accounts.find(candidate =>
        !candidate.currency || candidate.currency.toUpperCase() === selectedFiat,
      ) ?? linkedAccount?.bank_accounts[0];
      const bankOwner = linkedAccount;
      let revealedBank = bank;
      if (bankOwner && bank) {
        try {
          const revealedAccount = revealedAccountSecretsByAccount[bankOwner.id]
            ?? await revealTradingAccountSecrets(bankOwner.id);
          if (requestID !== bisqFormRequestID.current) return;
          setRevealedAccountSecretsByAccount(current => ({ ...current, [bankOwner.id]: revealedAccount }));
          revealedBank = revealedAccount.bank_accounts.find(candidate => candidate.id === bank.id) ?? bank;
        } catch {
          // Keep the blank editable form when local secrets cannot be revealed.
        }
      }
      let credentials = linkedAccount ? revealedCredentialsByAccount[linkedAccount.id] : undefined;
      if (linkedAccount && !credentials) {
        try {
          credentials = await revealTradingAccountCredentials(linkedAccount.id);
          if (requestID !== bisqFormRequestID.current) return;
          setRevealedCredentialsByAccount(current => ({ ...current, [linkedAccount.id]: credentials! }));
        } catch {
          // A prefill miss is not a form-loading failure; the user can enter values manually.
        }
      }

      const put = (field: string, value: string | null | undefined) => {
        const trimmed = value?.trim();
        if (field in values && trimmed) values[field] = trimmed;
      };
      if (revealedBank) {
        for (const field of Object.keys(values)) put(field, findDetail(revealedBank.details, field));
        put('accountName', `${bisqPaymentMethodLabel(methodID)} ${revealedBank.label || revealedBank.owner_name}`);
        put('holderName', revealedBank.owner_name);
        put('bankAccountName', revealedBank.owner_name);
        put('contact', revealedBank.owner_name);
        put('iban', revealedBank.details.iban);
        put('bic', revealedBank.details.bic);
        put('country', revealedBank.country);
        put('tradeCurrencies', revealedBank.currency);
        put('selectedTradeCurrency', revealedBank.currency);
      }
      if (linkedAccount && credentials) {
        put('accountName', `${bisqPaymentMethodLabel(methodID)} ${linkedAccount.provider}`);
        put('email', credentials.email);
        put('userName', credentials.payment_tag || credentials.email);
        put('holderName', credentials.payment_tag);
        put('phone', credentials.phone);
        put('mobileNr', credentials.phone);
        put('accountId', credentials.payment_tag);
        put('accountNr', credentials.payment_tag);
        put('cashTag', credentials.payment_tag);
      }
      setBisqFormValues({ ...values });
    } catch (err) {
      if (requestID === bisqFormRequestID.current) {
        setBisqPmError(err instanceof Error ? err.message : 'Failed to load Bisq payment account form');
      }
    } finally {
      if (requestID === bisqFormRequestID.current) setBisqFormLoading(false);
    }
  };

  const confirmBisqPaymentAccount = async () => {
    if (!bisqAccountForm?.supported || !bisqSelectedMethodID) return;
    setBisqPmBusyKey('create-confirm');
    setBisqPmError(null);
    try {
      const created = await createBisqPaymentAccount({
        payment_method_id: bisqSelectedMethodID,
        fields: bisqFormValues,
      });
      const catalog = catalogRowForBisqMethod(bisqSelectedMethodID, bisqCatalogRows);
      if (catalog?.name) {
        await upsertBisqPaymentAccountMapping({
          payment_method_name: catalog.name,
          currency: filters.fiat.toUpperCase(),
          bisq_payment_account_id: created.id,
          local_account_id: catalog.account_id ?? undefined,
        });
      }
      await loadBisqPaymentAccounts();
      resetBisqCreateForm();
    } catch (err) {
      // Intentionally keep the review step and entered values for correction/retry.
      setBisqPmError(err instanceof Error ? err.message : 'Bisq payment account creation failed');
    } finally {
      setBisqPmBusyKey(null);
    }
  };

  const handleCreateWallet = useCallback(
    async (account: TradingAccount) => {
      if (walletPassword.length < 8) {
        setLndWalletError('Wallet password must be at least 8 characters.');
        return;
      }
      if (walletPassword !== walletPasswordConfirm) {
        setLndWalletError('Passwords do not match.');
        return;
      }
      setCreatingWallet(true);
      setLndWalletError(null);
      setLndWalletNotice(null);
      try {
        // Save the password through the unified-api accounts path, then ask
        // taker-controller to generate the wallet from it.
        await updateAccount(account.id, {
          provider: account.provider,
          email: account.email ?? '',
          password: walletPassword,
          phone: account.phone ?? '',
          payment_tag: account.payment_tag ?? '',
        });
        const result = await initLNDWallet();
        setWalletPassword('');
        setWalletPasswordConfirm('');
        setLndWalletNotice(
          result.primary_address
            ? `Wallet created. Primary deposit address: ${result.primary_address}`
            : 'Wallet created.',
        );
        const state = await loadLndWalletState();
        if (state?.client_ready) {
          await loadLndWalletStatus();
        }
        await load();
      } catch (err) {
        setLndWalletError(err instanceof Error ? err.message : 'Failed to create wallet');
      } finally {
        setCreatingWallet(false);
      }
    },
    [walletPassword, walletPasswordConfirm, loadLndWalletState, loadLndWalletStatus, load],
  );

  const triggerHealthCheck = async (account: TradingAccount) => {
    setCheckingHealthByAccount(prev => ({ ...prev, [account.id]: true }));
    setError(null);
    try {
      const result = await runAccountHealthCheck(account.id);
      setAccounts(prev => prev.map(item => (item.id === result.account.id ? result.account : item)));
      reloadCEXPermissions?.();
      dispatchUi({
        type: 'UPDATE',
        update: state => ({
          ...state,
          healthMessageByAccount: {
            ...state.healthMessageByAccount,
            [account.id]: {
              message: result.message,
              healthy: result.healthy,
              keys: result.keys,
            },
          },
        }),
      });
      if (result.keys && result.keys.length > 0 && account.api_keys.length > 0) {
        setExpandedId(account.id);
        openSection(account.id, 'apiKeys');
      }
    } catch (err) {
      dispatchUi({
        type: 'UPDATE',
        update: state => ({
          ...state,
          healthMessageByAccount: {
            ...state.healthMessageByAccount,
            [account.id]: {
              message: err instanceof Error ? err.message : 'Health check failed',
              healthy: false,
            },
          },
        }),
      });
    } finally {
      setCheckingHealthByAccount(prev => {
        const next = { ...prev };
        delete next[account.id];
        return next;
      });
    }
  };

  const toggleCredentialReveal = async (account: TradingAccount, field: CredentialField) => {
    if (visibleCredentialFieldsByAccount[account.id]?.[field]) {
      setVisibleCredentialFieldsByAccount(prev => ({
        ...prev,
        [account.id]: { ...prev[account.id], [field]: false },
      }));
      return;
    }

    if (!revealedCredentialsByAccount[account.id]) {
      setRevealingCredentialsByAccount(prev => ({ ...prev, [account.id]: true }));
      setError(null);
      try {
        const credentials = await revealTradingAccountCredentials(account.id);
        setRevealedCredentialsByAccount(prev => ({ ...prev, [account.id]: credentials }));
      } catch (err) {
        setError(err instanceof Error ? err.message : 'Failed to reveal account credentials');
        setRevealingCredentialsByAccount(prev => ({ ...prev, [account.id]: false }));
        return;
      } finally {
        setRevealingCredentialsByAccount(prev => ({ ...prev, [account.id]: false }));
      }
    }

    setVisibleCredentialFieldsByAccount(prev => ({
      ...prev,
      [account.id]: { ...prev[account.id], [field]: true },
    }));
  };

  const toggleAccountSecretReveal = async (account: TradingAccount, field: string) => {
    if (visibleAccountSecretsByAccount[account.id]?.[field]) {
      setVisibleAccountSecretsByAccount(prev => ({ ...prev, [account.id]: { ...prev[account.id], [field]: false } }));
      return;
    }
    if (!revealedAccountSecretsByAccount[account.id]) {
      setRevealingCredentialsByAccount(prev => ({ ...prev, [account.id]: true }));
      setError(null);
      try {
        const revealed = await revealTradingAccountSecrets(account.id);
        setRevealedAccountSecretsByAccount(prev => ({ ...prev, [account.id]: revealed }));
      } catch (err) {
        setError(err instanceof Error ? err.message : 'Failed to reveal account secrets');
        return;
      } finally {
        setRevealingCredentialsByAccount(prev => ({ ...prev, [account.id]: false }));
      }
    }
    setVisibleAccountSecretsByAccount(prev => ({ ...prev, [account.id]: { ...prev[account.id], [field]: true } }));
  };

  const toggleChatTemplateVariableReveal = async (visibilityKey: string, account: TradingAccount | undefined) => {
    if (!account) return;
    if (visibleChatTemplateVariables[visibilityKey]) {
      setVisibleChatTemplateVariables(prev => ({ ...prev, [visibilityKey]: false }));
      return;
    }
    if (!revealedAccountSecretsByAccount[account.id]) {
      setRevealingChatTemplateVariablesByAccount(prev => ({ ...prev, [account.id]: true }));
      setError(null);
      try {
        const revealed = await revealTradingAccountSecrets(account.id);
        setRevealedAccountSecretsByAccount(prev => ({ ...prev, [account.id]: revealed }));
      } catch (err) {
        setError(err instanceof Error ? err.message : 'Failed to reveal account details');
        return;
      } finally {
        setRevealingChatTemplateVariablesByAccount(prev => ({ ...prev, [account.id]: false }));
      }
    }
    setVisibleChatTemplateVariables(prev => ({ ...prev, [visibilityKey]: true }));
  };

  const startBankAccountEdit = async (account: TradingAccount, bankAccount: TradingBankAccount) => {
    setRevealingCredentialsByAccount(prev => ({ ...prev, [account.id]: true }));
    setError(null);
    try {
      const revealedAccount = revealedAccountSecretsByAccount[account.id]
        ?? await revealTradingAccountSecrets(account.id);
      setRevealedAccountSecretsByAccount(prev => ({ ...prev, [account.id]: revealedAccount }));
      const revealedBank = revealedAccount.bank_accounts.find(item => item.id === bankAccount.id);
      setEditingBankAccountById(prev => ({
        ...prev,
        [bankAccount.id]: {
          label: bankAccount.label ?? '',
          owner_name: revealedBank?.owner_name ?? bankAccount.owner_name,
          currency: bankAccount.currency,
          country: bankAccount.country ?? '',
          scheme: bankAccount.scheme,
          iban: revealedBank?.details.iban ?? bankAccount.details.iban ?? '',
          bic: revealedBank?.details.bic ?? bankAccount.details.bic ?? '',
          is_active: bankAccount.is_active,
        },
      }));
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to reveal bank account details');
    } finally {
      setRevealingCredentialsByAccount(prev => ({ ...prev, [account.id]: false }));
    }
  };

  const toggleLocalSecretVisibility = (accountID: number, field: string) => {
    setVisibleAccountSecretsByAccount(prev => ({
      ...prev,
      [accountID]: { ...prev[accountID], [field]: !prev[accountID]?.[field] },
    }));
  };

  const startAccountEdit = (account: TradingAccount) => {
    setEditingAccountId(account.id);
    setEditingAccount({
      provider: account.provider,
      category: account.category,
      email: account.email ?? '',
      password: account.password ?? '',
      phone: account.phone ?? '',
      payment_tag: account.payment_tag ?? '',
    });
  };

  const renderTOTPSection = (account: TradingAccount) => {
    if (!showDexIdentitySections(account.provider)) {
      return null;
    }
    const draft = newTOTPByAccount[account.id] ?? { secret: '', is_active: true };
    const open = !!openSectionsByAccount[account.id]?.totp;
    const showNew = !!showNewFormByAccount[account.id]?.totp;
    return (
      <CollapsibleSection
        title="TOTP Secrets"
        count={account.totp_secrets.length}
        open={open}
        onToggle={() => toggleSection(account.id, 'totp')}
        actions={
          <button
            type="button"
            className={compactButtonCls}
            onClick={() => setShowNewForm(account.id, 'totp', !showNew)}
          >
            {showNew ? 'Cancel' : 'Add'}
          </button>
        }
      >
        {account.totp_secrets.map(secret => {
          const edit = editingTOTPById[secret.id];
          const secretField = `totp:${secret.id}`;
          const revealedSecret = revealedAccountSecretsByAccount[account.id]?.totp_secrets.find(item => item.id === secret.id)?.secret;
          const secretVisible = visibleAccountSecretsByAccount[account.id]?.[secretField] === true;
          return (
            <SecretItem
              key={secret.id}
              forceOpen={!!edit}
              title={`Secret #${secret.id}`}
              meta={secret.is_active ? 'Active' : 'Inactive'}
              summary={secret.secret.length > 48 ? `${secret.secret.slice(0, 48)}…` : secret.secret}
              actions={
                !edit ? (
                  <>
                    <button
                      type="button"
                      className={compactButtonCls}
                      onClick={() =>
                        setEditingTOTPById(prev => ({
                          ...prev,
                          [secret.id]: { secret: secret.secret, is_active: secret.is_active },
                        }))
                      }
                    >
                      Edit
                    </button>
                    <button
                      type="button"
                      className={`${compactButtonCls} text-red`}
                      onClick={() => withReload(async () => { await deleteTOTPSecret(secret.id); })}
                    >
                      Del
                    </button>
                  </>
                ) : null
              }
            >
              {edit ? (
                <div className="grid gap-1.5">
                  <textarea
                    className={textareaCls}
                    value={edit.secret}
                    onChange={e => setEditingTOTPById(prev => ({ ...prev, [secret.id]: { ...edit, secret: e.target.value } }))}
                  />
                  <label className="flex items-center gap-2 text-xs text-muted">
                    <input
                      type="checkbox"
                      checked={edit.is_active}
                      onChange={e => setEditingTOTPById(prev => ({ ...prev, [secret.id]: { ...edit, is_active: e.target.checked } }))}
                    />
                    Active
                  </label>
                  <div className="flex gap-1">
                    <button
                      type="button"
                      className={compactButtonCls}
                      onClick={() =>
                        withReload(async () => {
                          await updateTOTPSecret(secret.id, edit);
                          setEditingTOTPById(prev => {
                            const next = { ...prev };
                            delete next[secret.id];
                            return next;
                          });
                        })
                      }
                    >
                      Save
                    </button>
                    <button
                      type="button"
                      className={compactButtonCls}
                      onClick={() =>
                        setEditingTOTPById(prev => {
                          const next = { ...prev };
                          delete next[secret.id];
                          return next;
                        })
                      }
                    >
                      Cancel
                    </button>
                  </div>
                </div>
              ) : (
                <div className="grid gap-1">
                  <div className="flex items-start gap-1">
                    <pre className="min-w-0 flex-1 overflow-x-auto rounded border border-border bg-surface p-2 text-[0.65rem] text-text whitespace-pre-wrap break-all">{secretVisible ? revealedSecret : '••••••••'}</pre>
                    <button type="button" className="text-muted hover:text-text" aria-label={secretVisible ? 'Hide TOTP secret' : 'Show TOTP secret'} onClick={() => void toggleAccountSecretReveal(account, secretField)} disabled={revealingCredentialsByAccount[account.id] === true}>👁</button>
                  </div>
                  <div className="text-[0.65rem] text-muted">Created {formatDate(secret.created_at)}</div>
                </div>
              )}
            </SecretItem>
          );
        })}
        {showNew ? (
          <ResourceCard title="New TOTP">
            <div className="grid gap-1.5">
              <textarea
                className={textareaCls}
                value={draft.secret}
                onChange={e => setNewTOTPByAccount(prev => ({ ...prev, [account.id]: { ...draft, secret: e.target.value } }))}
                placeholder="TOTP secret"
              />
              <label className="flex items-center gap-2 text-xs text-muted">
                <input
                  type="checkbox"
                  checked={draft.is_active}
                  onChange={e => setNewTOTPByAccount(prev => ({ ...prev, [account.id]: { ...draft, is_active: e.target.checked } }))}
                />
                Active
              </label>
              <div className="flex justify-end">
                <button
                  type="button"
                  className={compactButtonCls}
                  onClick={() =>
                    withReload(async () => {
                      await createTOTPSecret(account.id, draft);
                      setNewTOTPByAccount(prev => ({ ...prev, [account.id]: { secret: '', is_active: true } }));
                      setShowNewForm(account.id, 'totp', false);
                    })
                  }
                >
                  Create
                </button>
              </div>
            </div>
          </ResourceCard>
        ) : null}
        {!showNew && account.totp_secrets.length === 0 ? (
          <div className="text-[0.65rem] text-muted px-1">No TOTP secrets yet.</div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderPasskeysSection = (account: TradingAccount) => {
    if (!showDexIdentitySections(account.provider)) {
      return null;
    }
    const draft = newPasskeyByAccount[account.id] ?? {
      credential_id: '',
      rp_id: '',
      private_key_pkcs8: '',
      user_handle: '',
      sign_count: '0',
      is_active: true,
      last_used_at: '',
    };
    const open = !!openSectionsByAccount[account.id]?.passkeys;
    const showNew = !!showNewFormByAccount[account.id]?.passkeys;
    return (
      <CollapsibleSection
        title="Passkeys"
        count={account.passkey_credentials.length}
        open={open}
        onToggle={() => toggleSection(account.id, 'passkeys')}
        actions={
          <button type="button" className={compactButtonCls} onClick={() => setShowNewForm(account.id, 'passkeys', !showNew)}>
            {showNew ? 'Cancel' : 'Add'}
          </button>
        }
      >
        {account.passkey_credentials.map(cred => {
          const edit = editingPasskeyById[cred.id];
          const passkeyField = `passkey:${cred.id}`;
          const credentialIDField = `passkey:${cred.id}:credential-id`;
          const userHandleField = `passkey:${cred.id}:user-handle`;
          const revealedPrivateKey = revealedAccountSecretsByAccount[account.id]?.passkey_credentials.find(item => item.id === cred.id)?.private_key_pkcs8;
          const form = edit ?? {
            credential_id: cred.credential_id,
            rp_id: cred.rp_id,
            private_key_pkcs8: cred.private_key_pkcs8,
            user_handle: cred.user_handle,
            sign_count: String(cred.sign_count),
            is_active: cred.is_active,
            last_used_at: cred.last_used_at ?? '',
          };
          return (
            <SecretItem
              key={cred.id}
              forceOpen={!!edit}
              title={cred.rp_id || `Passkey #${cred.id}`}
              meta={cred.is_active ? 'Active' : 'Inactive'}
              summary="Passkey credential stored"
              actions={
                !edit ? (
                  <>
                    <button type="button" className={compactButtonCls} onClick={() => setEditingPasskeyById(prev => ({ ...prev, [cred.id]: form }))}>Edit</button>
                    <button type="button" className={`${compactButtonCls} text-red`} onClick={() => withReload(async () => { await deletePasskey(cred.id); })}>Del</button>
                  </>
                ) : null
              }
            >
              {edit ? (
                <>
                  <div className="grid gap-1.5 md:grid-cols-2">
                    <input className={compactInputCls} value={form.credential_id} onChange={e => setEditingPasskeyById(prev => ({ ...prev, [cred.id]: { ...form, credential_id: e.target.value } }))} placeholder="Credential ID" />
                    <input className={compactInputCls} value={form.rp_id} onChange={e => setEditingPasskeyById(prev => ({ ...prev, [cred.id]: { ...form, rp_id: e.target.value } }))} placeholder="RP ID" />
                    <input className={compactInputCls} value={form.user_handle} onChange={e => setEditingPasskeyById(prev => ({ ...prev, [cred.id]: { ...form, user_handle: e.target.value } }))} placeholder="User handle" />
                    <input className={compactInputCls} value={form.sign_count} onChange={e => setEditingPasskeyById(prev => ({ ...prev, [cred.id]: { ...form, sign_count: e.target.value } }))} placeholder="Sign count" />
                    <input className={`${compactInputCls} md:col-span-2`} value={form.last_used_at} onChange={e => setEditingPasskeyById(prev => ({ ...prev, [cred.id]: { ...form, last_used_at: e.target.value } }))} placeholder="Last used at (ISO)" />
                    <label className="flex items-center gap-2 text-xs text-muted md:col-span-2">
                      <input type="checkbox" checked={form.is_active} onChange={e => setEditingPasskeyById(prev => ({ ...prev, [cred.id]: { ...form, is_active: e.target.checked } }))} />
                      Active
                    </label>
                    <textarea className={`${textareaCls} md:col-span-2`} value={form.private_key_pkcs8} onChange={e => setEditingPasskeyById(prev => ({ ...prev, [cred.id]: { ...form, private_key_pkcs8: e.target.value } }))} placeholder="Private key PKCS8" />
                    {pemInputNeedsNormalization(form.private_key_pkcs8) ? <span className="text-[0.62rem] text-yellow md:col-span-2" role="status">Contains escaped newlines (\n) as copied from JSON/env files — will be converted to real line breaks when saved.</span> : null}
                  </div>
                  <div className="mt-1.5 flex gap-1">
                    <button type="button" className={compactButtonCls} onClick={() => withReload(async () => {
                      await updatePasskey(cred.id, {
                        credential_id: form.credential_id,
                        rp_id: form.rp_id,
                        private_key_pkcs8: normalizePemInput(form.private_key_pkcs8).value,
                        user_handle: form.user_handle,
                        sign_count: Number(form.sign_count || 0),
                        is_active: form.is_active,
                        last_used_at: form.last_used_at || null,
                      });
                      setEditingPasskeyById(prev => { const next = { ...prev }; delete next[cred.id]; return next; });
                    })}>Save</button>
                    <button type="button" className={compactButtonCls} onClick={() => setEditingPasskeyById(prev => { const next = { ...prev }; delete next[cred.id]; return next; })}>Cancel</button>
                  </div>
                </>
              ) : (
                <div className="grid gap-1 text-[0.65rem] text-muted sm:grid-cols-2">
                  <div className="flex min-w-0 items-center gap-1 sm:col-span-2"><span className="min-w-0 truncate"><span className="text-text">Credential:</span> {visibleAccountSecretsByAccount[account.id]?.[credentialIDField] ? cred.credential_id : '••••••••'}</span><button type="button" className="text-muted hover:text-text" aria-label={visibleAccountSecretsByAccount[account.id]?.[credentialIDField] ? 'Hide passkey credential ID' : 'Show passkey credential ID'} onClick={() => toggleLocalSecretVisibility(account.id, credentialIDField)}>👁</button></div>
                  <div className="flex min-w-0 items-center gap-1"><span className="min-w-0 truncate"><span className="text-text">User handle:</span> {cred.user_handle ? (visibleAccountSecretsByAccount[account.id]?.[userHandleField] ? cred.user_handle : '••••••••') : '—'}</span>{cred.user_handle ? <button type="button" className="text-muted hover:text-text" aria-label={visibleAccountSecretsByAccount[account.id]?.[userHandleField] ? 'Hide passkey user handle' : 'Show passkey user handle'} onClick={() => toggleLocalSecretVisibility(account.id, userHandleField)}>👁</button> : null}</div>
                  <div><span className="text-text">Sign count:</span> {cred.sign_count}</div>
                  <div><span className="text-text">Last used:</span> {formatDate(cred.last_used_at)}</div>
                  <div><span className="text-text">Created:</span> {formatDate(cred.created_at)}</div>
                  <div className="flex items-center gap-1 sm:col-span-2"><span><span className="text-text">Private key:</span> {visibleAccountSecretsByAccount[account.id]?.[passkeyField] ? revealedPrivateKey : '••••••••'}</span><button type="button" className="text-muted hover:text-text" aria-label={visibleAccountSecretsByAccount[account.id]?.[passkeyField] ? 'Hide passkey private key' : 'Show passkey private key'} onClick={() => void toggleAccountSecretReveal(account, passkeyField)} disabled={revealingCredentialsByAccount[account.id] === true}>👁</button></div>
                </div>
              )}
            </SecretItem>
          );
        })}
        {showNew ? (
          <ResourceCard title="New Passkey">
            <div className="grid gap-1.5 md:grid-cols-2">
              <input className={compactInputCls} value={draft.credential_id} onChange={e => setNewPasskeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, credential_id: e.target.value } }))} placeholder="Credential ID" />
              <input className={compactInputCls} value={draft.rp_id} onChange={e => setNewPasskeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, rp_id: e.target.value } }))} placeholder="RP ID" />
              <input className={compactInputCls} value={draft.user_handle} onChange={e => setNewPasskeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, user_handle: e.target.value } }))} placeholder="User handle" />
              <input className={compactInputCls} value={draft.sign_count} onChange={e => setNewPasskeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, sign_count: e.target.value } }))} placeholder="Sign count" />
              <input className={`${compactInputCls} md:col-span-2`} value={draft.last_used_at} onChange={e => setNewPasskeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, last_used_at: e.target.value } }))} placeholder="Last used at (ISO)" />
              <label className="flex items-center gap-2 text-xs text-muted md:col-span-2">
                <input type="checkbox" checked={draft.is_active} onChange={e => setNewPasskeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, is_active: e.target.checked } }))} />
                Active
              </label>
              <textarea className={`${textareaCls} md:col-span-2`} value={draft.private_key_pkcs8} onChange={e => setNewPasskeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, private_key_pkcs8: e.target.value } }))} placeholder="Private key PKCS8" />
              {pemInputNeedsNormalization(draft.private_key_pkcs8) ? <span className="text-[0.62rem] text-yellow md:col-span-2" role="status">Contains escaped newlines (\n) as copied from JSON/env files — will be converted to real line breaks when saved.</span> : null}
            </div>
            <div className="mt-1.5 flex justify-end">
              <button type="button" className={compactButtonCls} onClick={() => withReload(async () => {
                await createPasskey(account.id, {
                  credential_id: draft.credential_id,
                  rp_id: draft.rp_id,
                  private_key_pkcs8: normalizePemInput(draft.private_key_pkcs8).value,
                  user_handle: draft.user_handle,
                  sign_count: Number(draft.sign_count || 0),
                  is_active: draft.is_active,
                  last_used_at: draft.last_used_at || null,
                });
                setNewPasskeyByAccount(prev => ({
                  ...prev,
                  [account.id]: { credential_id: '', rp_id: '', private_key_pkcs8: '', user_handle: '', sign_count: '0', is_active: true, last_used_at: '' },
                }));
                setShowNewForm(account.id, 'passkeys', false);
              })}>Create</button>
            </div>
          </ResourceCard>
        ) : null}
        {!showNew && account.passkey_credentials.length === 0 ? (
          <div className="text-[0.65rem] text-muted px-1">No passkeys yet.</div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderLNDBackupSection = (account: TradingAccount) => {
    const backup = account.lnd_channel_backup;
    const seed = account.seeds[0];
    const open = openSectionsByAccount[account.id]?.lndBackup ?? true;
    const backupItems = Number(!!account.password) + Number(!!seed) + Number(!!backup);

    return (
      <CollapsibleSection
        title="Backup"
        count={backupItems}
        open={open}
        onToggle={() => toggleSection(account.id, 'lndBackup')}
      >
        <p className="text-[0.65rem] text-muted leading-relaxed px-1">
          Disaster-recovery material stored for this wallet: password, aezeed seed, and static channel backup metadata.
        </p>
        <div className="grid gap-1.5">
          <BackupField title="Wallet password">
            {account.password ? (
              <SecretRevealValue
                value={revealedCredentialsByAccount[account.id]?.password}
                visible={visibleCredentialFieldsByAccount[account.id]?.password === true}
                onToggle={() => void toggleCredentialReveal(account, 'password')}
                disabled={revealingCredentialsByAccount[account.id] === true}
                revealLabel="wallet password"
              />
            ) : (
              <div className="text-[0.65rem] text-muted">Set the wallet password in Account → Edit before starting taker-controller.</div>
            )}
          </BackupField>

          <BackupField title="Aezeed seed" meta={seed ? formatDate(seed.created_at) : undefined}>
            {seed ? (
              <SecretRevealValue
                value={revealedAccountSecretsByAccount[account.id]?.seeds.find(item => item.id === seed.id)?.seed_phrase}
                visible={visibleAccountSecretsByAccount[account.id]?.[`seed:${seed.id}`] === true}
                onToggle={() => void toggleAccountSecretReveal(account, `seed:${seed.id}`)}
                disabled={revealingCredentialsByAccount[account.id] === true}
                revealLabel="aezeed seed"
              />
            ) : (
              <div className="text-[0.65rem] text-muted">
                No aezeed stored yet — set the wallet password and start taker-controller to generate one.
              </div>
            )}
          </BackupField>

          <BackupField title="Channel backup" meta={backup ? formatDate(backup.created_at) : undefined}>
            {backup ? (
              <div className="rounded border border-border bg-surface px-2 py-1.5 grid gap-1 text-xs text-muted sm:grid-cols-2">
                <div><span className="text-text">Channels:</span> {backup.channel_count}</div>
                <div><span className="text-text">Backed up:</span> {formatDate(backup.created_at)}</div>
                <div><span className="text-text">Size:</span> {formatFileSize(backup.backup_size_bytes)}</div>
                <div className="sm:col-span-2"><span className="text-text">SHA256:</span> {backup.backup_sha256}</div>
              </div>
            ) : (
              <div className="text-[0.65rem] text-muted">
                No static channel backup in the database yet — taker-controller exports after LND starts.
              </div>
            )}
          </BackupField>
        </div>
      </CollapsibleSection>
    );
  };

  const renderLightningManagementSection = (account: TradingAccount) => {
    const open = openSectionsByAccount[account.id]?.lightningManagement ?? true;
    const channelCount = lndWalletStatus?.channels?.length ?? 0;
    const state = lndWalletState;
    const stillLoading = lndWalletStateLoading && !state;
    const showWizard = state?.can_create ?? false;
    const showLockedNotice = !!state && state.wallet_exists && !state.client_ready;
    const showUnreachable = !!state && !state.lnd_reachable && !state.wallet_exists && !state.can_create;
    const showManagement = state?.client_ready ?? false;
    const selectedPreset = lndChannelPresets.find(preset => preset.id === selectedLndChannelPresetID);
    return (
      <CollapsibleSection
        title="Lightning management"
        count={channelCount}
        open={open}
        onToggle={() => toggleSection(account.id, 'lightningManagement')}
        actions={
          <button
            type="button"
            className={compactButtonCls}
            disabled={lndWalletLoading}
            onClick={() => void loadLndWalletStatus()}
          >
            {lndWalletLoading ? '…' : 'Refresh'}
          </button>
        }
      >
        {showManagement ? (
          <p className="text-[0.65rem] text-muted leading-relaxed px-1">
            Live channel and peer status from LND via taker-controller. Open or close channels below.
          </p>
        ) : null}
        {lndWalletNotice ? (
          <div className="text-[0.65rem] text-green px-1">{lndWalletNotice}</div>
        ) : null}
        {lndWalletError ? (
          <div className="text-[0.65rem] text-red px-1">{lndWalletError}</div>
        ) : null}
        {stillLoading ? (
          <div className="text-[0.65rem] text-muted px-1">Checking wallet status…</div>
        ) : null}
        {showWizard ? (
          <div className="grid gap-2 rounded border border-border bg-bg px-2 py-2">
            <div className="text-xs font-semibold text-text">Create a new Lightning wallet</div>
            <p className="text-[0.65rem] text-muted leading-relaxed">
              No LND wallet exists yet. Choose a wallet password (min. 8 characters) — it
              encrypts the wallet and is required to unlock it on every restart. taker-controller
              generates a fresh 24-word seed and stores it under this account&apos;s backup.
            </p>
            <input
              type="password"
              autoComplete="new-password"
              className={compactInputCls}
              value={walletPassword}
              onChange={e => setWalletPassword(e.target.value)}
              placeholder="Wallet password"
            />
            <input
              type="password"
              autoComplete="new-password"
              className={compactInputCls}
              value={walletPasswordConfirm}
              onChange={e => setWalletPasswordConfirm(e.target.value)}
              placeholder="Confirm password"
            />
            <div className="flex justify-end">
              <button
                type="button"
                className={compactPrimaryButtonCls}
                disabled={
                  creatingWallet ||
                  walletPassword.length < 8 ||
                  walletPassword !== walletPasswordConfirm
                }
                onClick={() => void handleCreateWallet(account)}
              >
                {creatingWallet ? 'Creating…' : 'Create wallet'}
              </button>
            </div>
          </div>
        ) : null}
        {showLockedNotice ? (
          <div className="text-[0.65rem] text-red px-1 leading-relaxed">
            LND wallet is unavailable: {state?.last_init_error || 'taker-controller has not completed LND initialization yet.'}
          </div>
        ) : null}
        {showUnreachable ? (
          <div className="text-[0.65rem] text-muted px-1">
            LND is not reachable yet. Wait for the node to start, then refresh.
          </div>
        ) : null}
        {showManagement ? (
          <>
        <SecretItem title="Public nodes" summary="Choose a verified public peer, then confirm the channel opening">
          <div className="grid gap-1.5">
            <select
              className={compactInputCls}
              value={selectedLndChannelPresetID}
              onChange={event => setSelectedLndChannelPresetID(event.target.value)}
            >
              <option value="">Choose a public node…</option>
              {lndChannelPresets.map(preset => (
                <option key={preset.id} value={preset.id}>{preset.name}</option>
              ))}
            </select>
            {selectedPreset ? (
              <div className="rounded border border-border bg-bg px-2 py-1.5 grid gap-1 text-xs text-muted">
                <div><span className="text-text">Node:</span> {selectedPreset.name}</div>
                <div><span className="text-text">Pubkey:</span> {truncatePubkey(selectedPreset.node_pubkey)}</div>
                <div><span className="text-text">Host:</span> {selectedPreset.peer_host}</div>
                <div><span className="text-text">Minimum funding:</span> {formatSats(selectedPreset.min_funding_amount_sat)}</div>
                {selectedPreset.warning ? <div className="text-yellow">{selectedPreset.warning}</div> : null}
                <div>
                  <a className="text-accent underline" href={selectedPreset.source_url} target="_blank" rel="noreferrer">
                    Source (verified {selectedPreset.verified_at})
                  </a>
                </div>
              </div>
            ) : (
              <div className="text-[0.65rem] text-muted">Only peers with operator-published connection details are listed here.</div>
            )}
            <div className="grid gap-1.5 md:grid-cols-2">
              <input
                className={compactInputCls}
                value={openChannelForm.localFundingAmountSat}
                onChange={e => setOpenChannelForm(prev => ({ ...prev, localFundingAmountSat: e.target.value }))}
                placeholder="Local funding (sats)"
              />
              <input
                className={compactInputCls}
                value={openChannelForm.pushSat}
                onChange={e => setOpenChannelForm(prev => ({ ...prev, pushSat: e.target.value }))}
                placeholder="Push amount (sats)"
              />
              <input
                className={compactInputCls}
                value={openChannelForm.satPerVbyte}
                onChange={e => setOpenChannelForm(prev => ({ ...prev, satPerVbyte: e.target.value }))}
                placeholder="Fee rate (whole sat/vB, required)"
              />
              <label className="flex items-center gap-2 text-xs text-muted">
                <input
                  type="checkbox"
                  checked={openChannelForm.private}
                  onChange={e => setOpenChannelForm(prev => ({ ...prev, private: e.target.checked }))}
                />
                Private channel
              </label>
            </div>
            <div className="flex justify-end">
              <button
                type="button"
                className={compactPrimaryButtonCls}
                disabled={openingChannel || !selectedPreset || !openChannelForm.localFundingAmountSat.trim()}
                onClick={() => void handleOpenChannel('preset')}
              >
                {openingChannel ? 'Submitting…' : 'Connect and open channel'}
              </button>
            </div>
          </div>
        </SecretItem>
        <SecretItem title="Open channel" summary="Expand to connect to a hub and fund a new channel">
          <div className="grid gap-1.5 md:grid-cols-2">
            <input
              className={compactInputCls}
              value={openChannelForm.nodePubkey}
              onChange={e => {
                setSelectedLndChannelPresetID('');
                setOpenChannelForm(prev => ({ ...prev, nodePubkey: e.target.value }));
              }}
              placeholder="Hub node pubkey"
            />
            <input
              className={compactInputCls}
              value={openChannelForm.peerHost}
              onChange={e => {
                setSelectedLndChannelPresetID('');
                setOpenChannelForm(prev => ({ ...prev, peerHost: e.target.value }));
              }}
              placeholder="Peer host (ip:9735)"
            />
            <input
              className={compactInputCls}
              value={openChannelForm.localFundingAmountSat}
              onChange={e => setOpenChannelForm(prev => ({ ...prev, localFundingAmountSat: e.target.value }))}
              placeholder="Local funding (sats)"
            />
            <input
              className={compactInputCls}
              value={openChannelForm.pushSat}
              onChange={e => setOpenChannelForm(prev => ({ ...prev, pushSat: e.target.value }))}
              placeholder="Push amount (sats)"
            />
            <input
              className={compactInputCls}
              value={openChannelForm.satPerVbyte}
              onChange={e => setOpenChannelForm(prev => ({ ...prev, satPerVbyte: e.target.value }))}
              placeholder="Fee rate (whole sat/vB, required)"
            />
            <label className="flex items-center gap-2 text-xs text-muted">
              <input
                type="checkbox"
                checked={openChannelForm.private}
                onChange={e => setOpenChannelForm(prev => ({ ...prev, private: e.target.checked }))}
              />
              Private channel
            </label>
          </div>
          <div className="mt-1.5 flex justify-end">
            <button
              type="button"
              className={compactPrimaryButtonCls}
              disabled={openingChannel || !openChannelForm.nodePubkey.trim()}
              onClick={() => void handleOpenChannel('manual')}
            >
              {openingChannel ? 'Opening…' : 'Open manual channel'}
            </button>
          </div>
        </SecretItem>
        {lndWalletLoading && !lndWalletStatus ? (
          <div className="text-[0.65rem] text-muted px-1">Loading Lightning status…</div>
        ) : null}
        {lndWalletStatus ? (
          <div className="grid gap-2">
            <div className="rounded border border-border bg-bg px-2 py-1.5 grid gap-1 text-xs text-muted sm:grid-cols-2">
              <div><span className="text-text">Node:</span> {lndWalletStatus.node.alias || truncatePubkey(lndWalletStatus.node.identity_pubkey)}</div>
              <div><span className="text-text">Peers:</span> {lndWalletStatus.node.num_peers}</div>
              <div><span className="text-text">Chain sync:</span> {lndWalletStatus.node.synced_to_chain ? 'Synced' : 'Syncing'}</div>
              <div><span className="text-text">Graph sync:</span> {lndWalletStatus.node.synced_to_graph ? 'Synced' : 'Syncing'}</div>
              <div className="sm:col-span-2"><span className="text-text">Checked:</span> {formatDate(lndWalletStatus.checked_at)}</div>
            </div>
            {lndWalletStatus.channels.length === 0 ? (
              <div className="text-[0.65rem] text-muted px-1">No open Lightning channels.</div>
            ) : (
              lndWalletStatus.channels.map(channel => {
                const hubLabel = channel.remote_alias || truncatePubkey(channel.remote_pubkey);
                return (
                  <div key={channel.channel_point} className="rounded border border-border bg-surface px-2 py-1.5 grid gap-1.5">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-xs font-semibold text-text">{hubLabel}</span>
                      <span className={`rounded-full border px-1.5 py-0.5 text-[0.65rem] font-medium ${channelHealthClass(channel.health)}`}>
                        {channelHealthLabel(channel.health)}
                      </span>
                      {channel.private ? (
                        <span className="rounded-full border border-border px-1.5 py-0.5 text-[0.65rem] text-muted">Private</span>
                      ) : null}
                    </div>
                    <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
                      <div><span className="text-text">Hub pubkey:</span> {truncatePubkey(channel.remote_pubkey)}</div>
                      <div><span className="text-text">Peer:</span> {channel.peer_address || '—'}</div>
                      <div><span className="text-text">Capacity:</span> {formatSats(channel.capacity_sat)}</div>
                      <div><span className="text-text">Local balance:</span> {formatSats(channel.local_balance_sat)}</div>
                      <div><span className="text-text">Remote balance:</span> {formatSats(channel.remote_balance_sat)}</div>
                      <div><span className="text-text">Active:</span> {channel.active ? 'Yes' : 'No'}</div>
                    </div>
                    <div className="flex flex-wrap gap-1 pt-0.5">
                      <button
                        type="button"
                        className={compactButtonCls}
                        disabled={closingChannelPoint === channel.channel_point}
                        onClick={() => void handleCloseChannel(channel.channel_point, false)}
                      >
                        {closingChannelPoint === channel.channel_point ? 'Closing…' : 'Close'}
                      </button>
                      <button
                        type="button"
                        className={`${compactButtonCls} text-red`}
                        disabled={closingChannelPoint === channel.channel_point}
                        onClick={() => void handleCloseChannel(channel.channel_point, true)}
                      >
                        Force close
                      </button>
                    </div>
                  </div>
                );
              })
            )}
            {lndWalletStatus.pending_channels.length > 0 ? (
              <div className="grid gap-1.5">
                <div className="text-[0.65rem] font-semibold uppercase tracking-wide text-muted px-1">Pending</div>
                <div className="grid gap-1.5 sm:grid-cols-2 xl:grid-cols-3">
                  {lndWalletStatus.pending_channels.map((pending, index) => (
                    <div key={`${pending.remote_pubkey}-${pending.state}-${index}`} className="rounded border border-border bg-bg px-2 py-1.5 text-xs text-muted">
                      <div><span className="text-text">Hub:</span> {pending.remote_alias || truncatePubkey(pending.remote_pubkey)}</div>
                      <div><span className="text-text">State:</span> {pending.state}</div>
                      <div><span className="text-text">Capacity:</span> {formatSats(pending.capacity_sat)}</div>
                    </div>
                  ))}
                </div>
              </div>
            ) : null}
          </div>
        ) : null}
          </>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderWalletAddressesSection = (account: TradingAccount) => {
    const open = openSectionsByAccount[account.id]?.walletAddresses ?? true;
    const onChainCount = lndWalletStatus?.addresses?.filter(entry => entry.kind === 'onchain').length ?? 0;
    return (
      <CollapsibleSection
        title="Wallet addresses"
        count={onChainCount}
        open={open}
        onToggle={() => toggleSection(account.id, 'walletAddresses')}
        actions={
          <button
            type="button"
            className={compactButtonCls}
            disabled={lndWalletLoading}
            onClick={() => void loadLndWalletStatus()}
          >
            {lndWalletLoading ? '…' : 'Refresh'}
          </button>
        }
      >
        <p className="text-[0.65rem] text-muted leading-relaxed px-1">
          Lightning node identity and on-chain deposit addresses from LND. Lightning payments use invoices, not static addresses.
        </p>
        <div className="grid gap-1.5 px-1 sm:grid-cols-[1fr_auto] sm:items-end">
          <input
            className={compactInputCls}
            value={newAddressLabel}
            onChange={e => setNewAddressLabel(e.target.value)}
            placeholder="Optional label for new on-chain address"
          />
          <button
            type="button"
            className={compactPrimaryButtonCls}
            disabled={creatingAddress || lndWalletLoading}
            onClick={() => {
              setCreatingAddress(true);
              void (async () => {
                try {
                  await createLNDWalletAddress(newAddressLabel);
                  setNewAddressLabel('');
                  await loadLndWalletStatus();
                } catch (err) {
                  setLndWalletError(err instanceof Error ? err.message : 'Failed to create address');
                } finally {
                  setCreatingAddress(false);
                }
              })();
            }}
          >
            {creatingAddress ? 'Creating…' : 'New on-chain address'}
          </button>
        </div>
        {lndWalletLoading && !lndWalletStatus ? (
          <div className="text-[0.65rem] text-muted px-1">Loading addresses…</div>
        ) : null}
        {lndWalletStatus ? (
          <div className="grid gap-1.5">
            {lndWalletStatus.addresses.length === 0 ? (
              <div className="text-[0.65rem] text-muted px-1">No addresses returned from LND.</div>
            ) : (
              lndWalletStatus.addresses.map(entry => {
                const addressField = `lnd-address:${entry.kind}:${entry.address}`;
                const addressVisible = visibleAccountSecretsByAccount[account.id]?.[addressField] === true;
                return <div key={`${entry.kind}-${entry.address}`} className="rounded border border-border bg-bg px-2 py-1.5 grid gap-1 text-xs text-muted">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-text font-medium">
                      {entry.kind === 'lightning' ? 'Lightning node' : 'On-chain'}
                    </span>
                    {entry.label ? (
                      <span className="rounded-full border border-border px-1.5 py-0.5 text-[0.65rem]">{addressVisible ? entry.label : '••••••••'}</span>
                    ) : null}
                    {entry.is_internal ? (
                      <span className="rounded-full border border-border px-1.5 py-0.5 text-[0.65rem]">Internal</span>
                    ) : null}
                  </div>
                  <div className="flex items-start gap-1"><pre className="min-w-0 flex-1 overflow-x-auto whitespace-pre-wrap break-all text-[0.65rem] text-text">{addressVisible ? entry.address : '••••••••'}</pre><button type="button" className="text-muted hover:text-text" aria-label={addressVisible ? 'Hide wallet address' : 'Show wallet address'} onClick={() => toggleLocalSecretVisibility(account.id, addressField)}>👁</button></div>
                  {entry.kind === 'onchain' ? (
                    <div><span className="text-text">Balance:</span> {formatSats(entry.balance_sat)}</div>
                  ) : null}
                </div>;
              })
            )}
          </div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderAccountFileSection = (account: TradingAccount) => {
    const backup = account.account_file_backup;
    return (
      <div className="grid gap-1.5 pb-1.5 border-b border-border">
        <div className="grid gap-0.5">
          <span className="text-xs font-semibold text-text">Account file</span>
          <p className="text-[0.65rem] text-muted leading-relaxed">
            Latest backup stored in the database (not the live file in the Bisq container).
          </p>
        </div>
        {backup ? (
          <>
            <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
              <div><span className="text-text">File:</span> {backup.file_name}</div>
              <div><span className="text-text">Size:</span> {formatFileSize(backup.file_size_bytes)}</div>
              <div><span className="text-text">Modified:</span> {formatDate(backup.modified_at ?? backup.created_at)}</div>
              <div><span className="text-text">SHA256:</span> {truncateHash(backup.file_sha256)}</div>
            </div>
            <div className="flex items-center gap-2">
              <button
                type="button"
                className={compactButtonCls}
                disabled={bisqAccountFileDownloading === account.id}
                onClick={() => void (async () => {
                  setBisqAccountFileDownloading(account.id);
                  setBisqAccountFileError(null);
                  try {
                    const blob = await downloadBisqAccountFile(account.id);
                    const url = URL.createObjectURL(blob);
                    const link = document.createElement('a');
                    link.href = url;
                    link.download = backup.file_name || 'UserPayload';
                    link.click();
                    URL.revokeObjectURL(url);
                  } catch (err) {
                    setBisqAccountFileError(err instanceof Error ? err.message : 'Failed to download account file');
                  } finally {
                    setBisqAccountFileDownloading(null);
                  }
                })()}
              >
                {bisqAccountFileDownloading === account.id ? 'Preparing…' : 'Download account file'}
              </button>
              {bisqAccountFileError ? <span className="text-[0.65rem] text-red">{bisqAccountFileError}</span> : null}
            </div>
          </>
        ) : (
          <div className="text-[0.65rem] text-muted px-1">No account file backed up yet.</div>
        )}
        <a
          className={`${compactButtonCls} w-fit`}
          href={`/api/trading/accounts/${account.id}/bisq-data-directory`}
        >
          Download complete Bisq data directory
        </a>
        <p className="text-[0.65rem] text-muted leading-relaxed">
          Contains the full <span className="font-mono">Bisq/</span> directory for local Bisq 1 recovery. Close the local GUI before replacing its data directory.
        </p>
      </div>
    );
  };

  const renderSeedsSection = (account: TradingAccount) => {
    const isLndWallet = isLndWalletProvider(account.provider);
    if (isLndWallet || isCexAccount(account) || isBankAccount(account) || account.category === 'Fiat Transmitter' || !showDexIdentitySections(account.provider)) {
      return null;
    }
    const draft = newSeedByAccount[account.id] ?? { seed_phrase: '', wallet_created_at: '' };
    const open = !!openSectionsByAccount[account.id]?.seeds;
    const showNew = !isLndWallet && !!showNewFormByAccount[account.id]?.seeds;
    return (
      <CollapsibleSection
        title={isLndWallet ? 'Aezeed' : 'Seeds'}
        count={account.seeds.length}
        open={open}
        onToggle={() => toggleSection(account.id, 'seeds')}
        actions={
          isLndWallet ? null : (
            <button type="button" className={compactButtonCls} onClick={() => setShowNewForm(account.id, 'seeds', !showNew)}>
              {showNew ? 'Cancel' : 'Add'}
            </button>
          )
        }
      >
        {isLndWallet ? (
          <p className="text-[0.65rem] text-muted leading-relaxed px-1">
            Read-only backup of the aezeed LND generated on first wallet init.
          </p>
        ) : null}
        {account.seeds.map(seed => {
          const edit = !isLndWallet ? editingSeedById[seed.id] : undefined;
          const seedField = `seed:${seed.id}`;
          const revealedSeed = revealedAccountSecretsByAccount[account.id]?.seeds.find(item => item.id === seed.id)?.seed_phrase;
          const seedVisible = visibleAccountSecretsByAccount[account.id]?.[seedField] === true;
          const form = edit ?? { seed_phrase: seed.seed_phrase, wallet_created_at: seed.wallet_created_at ?? '' };
          return (
            <SecretItem
              key={seed.id}
              forceOpen={!!edit}
              title={isLndWallet ? 'Aezeed' : `Seed #${seed.id}`}
              meta={formatDate(seed.created_at)}
              summary={seed.seed_phrase.length > 56 ? `${seed.seed_phrase.slice(0, 56)}…` : seed.seed_phrase}
              actions={
                !isLndWallet && !edit ? (
                  <>
                    <button type="button" className={compactButtonCls} onClick={() => setEditingSeedById(prev => ({ ...prev, [seed.id]: form }))}>Edit</button>
                    <button type="button" className={`${compactButtonCls} text-red`} onClick={() => withReload(async () => { await deleteSeed(seed.id); })}>Del</button>
                  </>
                ) : null
              }
            >
              {edit ? (
                <>
                  <div className="grid gap-1.5">
                    <textarea className={textareaCls} value={form.seed_phrase} onChange={e => setEditingSeedById(prev => ({ ...prev, [seed.id]: { ...form, seed_phrase: e.target.value } }))} />
                    <input className={compactInputCls} value={form.wallet_created_at} onChange={e => setEditingSeedById(prev => ({ ...prev, [seed.id]: { ...form, wallet_created_at: e.target.value } }))} placeholder="Wallet created at (ISO)" />
                  </div>
                  <div className="mt-1.5 flex gap-1">
                    <button type="button" className={compactButtonCls} onClick={() => withReload(async () => {
                      await updateSeed(seed.id, { seed_phrase: form.seed_phrase, wallet_created_at: form.wallet_created_at || null });
                      setEditingSeedById(prev => { const next = { ...prev }; delete next[seed.id]; return next; });
                    })}>Save</button>
                    <button type="button" className={compactButtonCls} onClick={() => setEditingSeedById(prev => { const next = { ...prev }; delete next[seed.id]; return next; })}>Cancel</button>
                  </div>
                </>
              ) : (
                <div className="grid gap-1">
                  <div className="flex items-start gap-1"><pre className="min-w-0 flex-1 overflow-x-auto rounded border border-border bg-surface p-2 text-[0.65rem] text-text whitespace-pre-wrap break-all">{seedVisible ? revealedSeed : '••••••••'}</pre><button type="button" className="text-muted hover:text-text" aria-label={seedVisible ? 'Hide seed phrase' : 'Show seed phrase'} onClick={() => void toggleAccountSecretReveal(account, seedField)} disabled={revealingCredentialsByAccount[account.id] === true}>👁</button></div>
                  <div className="text-[0.65rem] text-muted">Wallet created: {formatDate(seed.wallet_created_at)}</div>
                </div>
              )}
            </SecretItem>
          );
        })}
        {showNew ? (
          <ResourceCard title="New Seed">
            <div className="grid gap-1.5">
              <textarea className={textareaCls} value={draft.seed_phrase} onChange={e => setNewSeedByAccount(prev => ({ ...prev, [account.id]: { ...draft, seed_phrase: e.target.value } }))} placeholder="Seed phrase" />
              <input className={compactInputCls} value={draft.wallet_created_at} onChange={e => setNewSeedByAccount(prev => ({ ...prev, [account.id]: { ...draft, wallet_created_at: e.target.value } }))} placeholder="Wallet created at (ISO)" />
            </div>
            <div className="mt-1.5 flex justify-end">
              <button type="button" className={compactButtonCls} onClick={() => withReload(async () => {
                await createSeed(account.id, { seed_phrase: draft.seed_phrase, wallet_created_at: draft.wallet_created_at || null });
                setNewSeedByAccount(prev => ({ ...prev, [account.id]: { seed_phrase: '', wallet_created_at: '' } }));
                setShowNewForm(account.id, 'seeds', false);
              })}>Create</button>
            </div>
          </ResourceCard>
        ) : null}
        {account.seeds.length === 0 ? (
          <div className="text-[0.65rem] text-muted px-1">
            {isLndWallet ? 'No aezeed stored yet — set the wallet password and start taker-controller to generate one.' : 'No seeds yet.'}
          </div>
        ) : null}
      </CollapsibleSection>
    );
  };

  // Creating a Bisq account is deliberately split into edit -> review -> confirm. Selecting a
  // method and entering review perform reads/local state changes only; confirm is the sole POST.
  const renderChatPaymentMethodsSection = (account: TradingAccount) => {
    const exchange = chatExchangeForProvider(account.provider);
    if (!exchange) return null;
    const exchangeLabel = chatExchangeLabel(exchange);
    const open = !!openSectionsByAccount[account.id]?.chatPaymentMethods;
    const methods = chatPaymentMethods.filter(method => {
      const hasTemplate = chatTemplatesByMethod[method.id]?.some(template => template.exchange === exchange);
      return method.is_active || hasTemplate;
    });

    const toggle = () => {
      const willOpen = !open;
      toggleSection(account.id, 'chatPaymentMethods');
      if (willOpen) void loadChatPaymentMethods();
    };

    return (
      <CollapsibleSection
        title="Chat payment methods"
        count={methods.length}
        open={open}
        onToggle={toggle}
        actions={
          <button type="button" className={compactButtonCls} disabled={chatPaymentMethodsLoading} onClick={() => void loadChatPaymentMethods()}>
            {chatPaymentMethodsLoading ? 'Refreshing…' : 'Refresh'}
          </button>
        }
      >
        <div className="grid gap-2">
          <p className="text-[0.65rem] text-muted">
            Add a message template for each payment method you use on {exchangeLabel}. These chat-only venues do not create a separate DEX payment account.
          </p>
          {chatPaymentMethodsError ? <p className="text-[0.65rem] text-red">{chatPaymentMethodsError}</p> : null}
          {chatPaymentMethodsLoading ? <p className="text-[0.65rem] text-muted">Loading payment methods…</p> : null}
          {!chatPaymentMethodsLoading && methods.length === 0 ? (
            <p className="rounded-md border border-dashed border-border px-2 py-2 text-[0.65rem] text-muted">
              No active payment methods are available. Add or activate one in the Payment Method Catalog first.
            </p>
          ) : null}
          {methods.map(method => {
            const tradeDirection = chatTemplateDirectionByMethod[method.id] ?? 'bid';
            const templateKey = `${method.id}:${tradeDirection}`;
            const template = chatTemplatesByMethod[method.id]?.find(candidate => candidate.exchange === exchange && (candidate.trade_direction ?? 'bid') === tradeDirection);
            const draft = chatTemplateDrafts[templateKey] ?? {
              template: template?.template ?? '',
              is_active: template?.is_active ?? true,
            };
            const expanded = expandedChatTemplateMethodID === method.id;
            const editing = expanded && chatTemplateEditingMethods[method.id] === true;
            const saving = chatTemplateSavingMethodID === templateKey;
            const linkedAccount = method.account_id == null ? undefined : accounts.find(candidate => candidate.id === method.account_id);
            const linkedBank = method.category === 'Bank'
              ? [...(linkedAccount?.bank_accounts ?? [])].sort((a, b) => Number(b.is_active) - Number(a.is_active) || a.id - b.id)[0]
              : undefined;
            const revealedAccount = linkedAccount ? revealedAccountSecretsByAccount[linkedAccount.id] : undefined;
            const revealedBank = linkedBank
              ? revealedAccount?.bank_accounts.find(candidate => candidate.id === linkedBank.id)
              : undefined;
            const variables = [
              { columnName: 'email', previewValue: revealedAccount?.email ?? '', hasSource: Boolean(linkedAccount), isNotSet: linkedAccount?.email == null },
              { columnName: 'phone', previewValue: revealedAccount?.phone ?? '', hasSource: Boolean(linkedAccount), isNotSet: linkedAccount?.phone == null },
              { columnName: 'payment_tag', previewValue: revealedAccount?.payment_tag ?? '', hasSource: Boolean(linkedAccount), isNotSet: linkedAccount?.payment_tag == null },
              ...(method.category === 'Bank' ? [{
                columnName: 'currency',
                previewValue: linkedBank?.currency ?? '',
                hasSource: Boolean(linkedBank),
                isNotSet: !linkedBank || !linkedBank.currency,
              }, {
                columnName: 'owner_name',
                previewValue: revealedBank?.owner_name ?? '',
                hasSource: Boolean(linkedBank),
                isNotSet: !linkedBank || !linkedBank.owner_name,
              }, {
                columnName: 'details_encrypted',
                previewValue: revealedBank?.details ? JSON.stringify(revealedBank.details) : '',
                hasSource: Boolean(linkedBank),
                isNotSet: !linkedBank || Object.keys(linkedBank.details).length === 0,
              }] : []),
            ];
            const insertVariable = (columnName: string) => {
              const textarea = chatTemplateTextareas.current[templateKey];
              const value = draft.template;
              const start = textarea?.selectionStart ?? value.length;
              const end = textarea?.selectionEnd ?? start;
              const placeholder = `{{${columnName}}}`;
              const nextValue = `${value.slice(0, start)}${placeholder}${value.slice(end)}`;
              setChatTemplateDrafts(current => ({ ...current, [templateKey]: { ...draft, template: nextValue } }));
              requestAnimationFrame(() => {
                const currentTextarea = chatTemplateTextareas.current[templateKey];
                currentTextarea?.focus();
                currentTextarea?.setSelectionRange(start + placeholder.length, start + placeholder.length);
              });
            };
            const openPanel = () => {
              setExpandedChatTemplateMethodID(method.id);
              setChatTemplateEditingMethods(current => ({ ...current, [method.id]: false }));
            };
            const closePanel = () => {
              setExpandedChatTemplateMethodID(current => current === method.id ? null : current);
              setChatTemplateEditingMethods(current => ({ ...current, [method.id]: false }));
            };
            const startEditing = () => {
              setChatTemplateDrafts(current => ({ ...current, [templateKey]: draft }));
              setChatTemplateEditingMethods(current => ({ ...current, [method.id]: true }));
            };
            const closeEditor = () => {
              setChatTemplateEditingMethods(current => ({ ...current, [method.id]: false }));
              setChatTemplateDrafts(current => {
                const next = { ...current };
                delete next[`${method.id}:bid`];
                delete next[`${method.id}:ask`];
                return next;
              });
            };
            const save = async () => {
              if (!draft.template.trim()) return;
              setChatTemplateSavingMethodID(templateKey);
              setChatPaymentMethodsError(null);
              try {
                const response = await updatePaymentMethodChatTemplate(method.id, exchange, {
                  template: draft.template.trim(),
                  is_active: draft.is_active,
                  trade_direction: tradeDirection,
                });
                setChatTemplatesByMethod(current => ({ ...current, [method.id]: response.chat_templates }));
                closeEditor();
              } catch (err) {
                setChatPaymentMethodsError(err instanceof Error ? err.message : 'Failed to save chat template');
              } finally {
                setChatTemplateSavingMethodID(null);
              }
            };
            const remove = async () => {
              if (!template) return;
              setChatTemplateSavingMethodID(templateKey);
              setChatPaymentMethodsError(null);
              try {
                await deletePaymentMethodChatTemplate(method.id, exchange, tradeDirection);
                setChatTemplatesByMethod(current => ({
                  ...current,
                  [method.id]: (current[method.id] ?? []).filter(candidate => !(candidate.exchange === exchange && (candidate.trade_direction ?? 'bid') === tradeDirection)),
                }));
                closeEditor();
              } catch (err) {
                setChatPaymentMethodsError(err instanceof Error ? err.message : 'Failed to remove chat template');
              } finally {
                setChatTemplateSavingMethodID(null);
              }
            };

            return (
              <div key={method.id} className="rounded-md border border-border bg-surface/40 p-2">
                <div className="flex items-center justify-between gap-2">
                  <div className="min-w-0 text-xs">
                    <span className="font-medium text-text">{method.name}</span>
                    {template ? (
                      <span className={`ml-2 text-[0.62rem] ${template.is_active ? 'text-green' : 'text-muted'}`}>
                        {template.is_active ? 'template active' : 'template inactive'}
                      </span>
                    ) : <span className="ml-2 text-[0.62rem] text-muted">no template</span>}
                  </div>
                  <button type="button" className={compactButtonCls} onClick={expanded ? closePanel : openPanel} disabled={saving}>
                    {expanded ? 'Close' : 'Open'}
                  </button>
                </div>
                {expanded ? (
                  <>
                    <div className="mt-2 flex gap-1 border-b border-border" role="tablist" aria-label={`${method.name} template direction`}>
                      {(['bid', 'ask'] as const).map(direction => (
                        <button
                          key={direction}
                          type="button"
                          role="tab"
                          aria-selected={tradeDirection === direction}
                          className={`rounded-t px-2 py-1 text-[0.62rem] font-medium uppercase ${direction === 'bid' ? 'text-green' : 'text-red'} ${tradeDirection === direction ? 'bg-surface' : 'opacity-60 hover:bg-surface hover:opacity-100'}`}
                          onClick={() => setChatTemplateDirectionByMethod(current => ({ ...current, [method.id]: direction }))}
                        >
                          {direction}
                        </button>
                      ))}
                    </div>
                    {editing ? (
                    <div className="mt-2 grid gap-2 md:grid-cols-[minmax(10rem,0.8fr)_minmax(0,2fr)]">
                    <div className="rounded border border-border bg-surface p-2">
                      <div className="mb-1 text-[0.65rem] font-medium text-text">Variables</div>
                      <div className="grid gap-1">
                        {variables.map(({ columnName, previewValue, hasSource, isNotSet }) => {
                          const referenced = draft.template.includes(`{{${columnName}}}`);
                          const visibilityKey = `${templateKey}:${columnName}`;
                          const visible = visibleChatTemplateVariables[visibilityKey] === true;
                          const revealing = linkedAccount ? revealingChatTemplateVariablesByAccount[linkedAccount.id] === true : false;
                          const displayValue = isNotSet ? 'not set' : visible ? previewValue || '—' : '••••••••';
                          return (
                            <div key={columnName} className={`flex min-w-0 items-start gap-1 rounded px-1 py-0.5 text-left text-[0.62rem] ${isNotSet ? 'text-muted opacity-60' : referenced ? 'text-green' : 'text-text'}`}>
                              <button
                                type="button"
                                className="flex min-w-0 flex-1 items-start justify-between gap-2 text-left hover:text-text"
                                onClick={() => insertVariable(columnName)}
                                title={`Insert {{${columnName}}}`}
                              >
                                <span className="shrink-0 font-mono">{columnName}:</span>
                                <span className="min-w-0 flex-1 whitespace-normal break-words" title={visible ? previewValue : undefined}>{displayValue}</span>
                              </button>
                              <button
                                type="button"
                                className="shrink-0 text-muted hover:text-text disabled:cursor-not-allowed disabled:opacity-50"
                                aria-label={visible ? `Hide ${columnName}` : `Show ${columnName}`}
                                onClick={() => void toggleChatTemplateVariableReveal(visibilityKey, linkedAccount)}
                                disabled={!hasSource || isNotSet || revealing}
                              >
                                👁
                              </button>
                            </div>
                          );
                        })}
                      </div>
                    </div>
                    <div className="grid gap-2">
                      <textarea
                        ref={textarea => { chatTemplateTextareas.current[templateKey] = textarea; }}
                        className={`${compactInputCls} min-h-20 resize-y`}
                        value={draft.template}
                        placeholder="Please send {{amount}} {{currency}} via this payment method."
                        onSelect={event => { chatTemplateTextareas.current[templateKey] = event.currentTarget; }}
                        onChange={event => setChatTemplateDrafts(current => ({
                          ...current,
                          [templateKey]: { ...draft, template: event.target.value },
                        }))}
                      />
                      <label className="inline-flex items-center gap-2 text-[0.65rem] text-muted">
                        <input
                          type="checkbox"
                          checked={draft.is_active}
                          onChange={event => setChatTemplateDrafts(current => ({
                            ...current,
                            [templateKey]: { ...draft, is_active: event.target.checked },
                          }))}
                        />
                        Use this template for {exchangeLabel}
                      </label>
                      <div className="flex justify-end gap-1.5">
                        {template ? <button type="button" className={`${compactButtonCls} text-red`} onClick={() => void remove()} disabled={saving}>Remove</button> : null}
                        <button type="button" className={compactPrimaryButtonCls} onClick={() => void save()} disabled={saving || !draft.template.trim()}>
                          {saving ? 'Saving…' : 'Save template'}
                        </button>
                      </div>
                    </div>
                    </div>
                    ) : (
                      <div className="mt-2 grid gap-2">
                        {template ? (
                          <>
                            <p className="whitespace-pre-wrap break-words rounded border border-border bg-surface p-2 text-xs text-text">
                              {template.template}
                            </p>
                            <div className="flex justify-end">
                              <button type="button" className={compactButtonCls} onClick={startEditing}>
                                Edit {tradeDirection.toUpperCase()} template
                              </button>
                            </div>
                          </>
                        ) : (
                          <button type="button" className={compactPrimaryButtonCls} onClick={startEditing}>
                            Add new {tradeDirection.toUpperCase()} template
                          </button>
                        )}
                      </div>
                    )}
                  </>
                ) : null}
              </div>
            );
          })}
        </div>
      </CollapsibleSection>
    );
  };

  const renderSavedPaymentMethodsSection = (account: TradingAccount) => {
    const open = !!openSectionsByAccount[account.id]?.bisqPaymentMethods;
    const selectedFiat = filters.fiat.toUpperCase();
    const supportedMethods = bisqSupportedMethods
      .filter((method, index, all) => method.id && all.findIndex(candidate => candidate.id === method.id) === index)
      .filter(method => {
        const row = catalogRowForBisqMethod(method.id, bisqCatalogRows);
        const linked = row?.account_id == null
          ? undefined
          : accounts.find(candidate => candidate.id === row.account_id);
        const bank = linked?.bank_accounts.find(candidate =>
          !candidate.currency || candidate.currency.toUpperCase() === selectedFiat,
        ) ?? linked?.bank_accounts[0];
        // A linked bank account's currency is reliable metadata. Methods without reliable
        // currency metadata remain visible rather than being guessed away.
        return !bank?.currency || bank.currency.toUpperCase() === selectedFiat;
      })
      .sort((a, b) => bisqPaymentMethodLabel(a.id).localeCompare(bisqPaymentMethodLabel(b.id)));
    const selectedCatalogRow = bisqSelectedMethodID
      ? catalogRowForBisqMethod(bisqSelectedMethodID, bisqCatalogRows)
      : undefined;
    const formCanReview = !!bisqAccountForm?.supported
      && !!bisqFormValues.accountName?.trim()
      && !bisqFormLoading;
    const creating = bisqPmBusyKey === 'create-confirm';

    const onToggle = () => {
      toggleSection(account.id, 'bisqPaymentMethods');
      if (!bisqPmLoaded && !bisqPmLoading) void loadBisqPaymentMethods();
    };

    return (
      <CollapsibleSection
        title="Saved payment methods"
        count={bisqPmAccounts.length}
        open={open}
        onToggle={onToggle}
        actions={
          <button
            type="button"
            className={compactButtonCls}
            disabled={bisqPmLoading}
            onClick={() => { void loadBisqPaymentMethods(); }}
          >
            {bisqPmLoading ? 'Refreshing…' : 'Refresh'}
          </button>
        }
      >
        {bisqPmError ? <div className="text-[0.65rem] text-red px-1">{bisqPmError}</div> : null}
        {!bisqPmLoaded && bisqPmLoading ? <div className="text-[0.65rem] text-muted px-1">Loading…</div> : null}
        {bisqPmLoaded ? (
          <div className="grid gap-2 rounded-md border border-border bg-surface/40 p-2">
            <label className="grid gap-1 text-[0.65rem] text-muted">
              Bisq 1 payment method for {selectedFiat}
              <select
                aria-label="Bisq 1 payment method"
                className={compactInputCls}
                value={bisqSelectedMethodID}
                disabled={bisqPmLoading || creating}
                onChange={event => { void handleBisqMethodSelection(event.target.value); }}
              >
                <option value="">Select a payment method…</option>
                {supportedMethods.map(method => {
                  const row = catalogRowForBisqMethod(method.id, bisqCatalogRows);
                  const available = !!row?.is_active && !!row?.is_linked;
                  let reason = '';
                  if (!row) reason = ' · unavailable locally';
                  else if (!row.is_active) reason = ' · inactive locally';
                  else if (!row.is_linked) reason = ' · not linked locally';
                  return (
                    <option key={method.id} value={method.id} disabled={!available}>
                      {bisqPaymentMethodLabel(method.id)}{reason}
                    </option>
                  );
                })}
              </select>
            </label>
            <div className="text-[0.6rem] text-muted">
              Methods supported by Bisq but unavailable in the local Payment Methods table stay visible in grey.
            </div>
            {bisqFormLoading ? <div className="text-[0.65rem] text-muted">Loading account form…</div> : null}
            {bisqAccountForm && !bisqAccountForm.supported ? (
              <div className="text-[0.65rem] text-yellow">
                This Bisq form cannot be rendered safely: {bisqAccountForm.unsupported_reason || 'unsupported form shape'}
              </div>
            ) : null}
            {bisqAccountForm?.supported && bisqFormStep === 'edit' ? (
              <div className="grid gap-2">
                {selectedCatalogRow ? (
                  <div className="text-[0.6rem] text-muted">
                    Local source: {selectedCatalogRow.name}{selectedCatalogRow.link_label ? ` · ${selectedCatalogRow.link_label}` : ''}. Prefilled values remain editable.
                  </div>
                ) : null}
                <div className="grid gap-1.5 sm:grid-cols-2">
                  {Object.keys(bisqAccountForm.fields).map(field => (
                    <label key={field} className="grid gap-1 text-[0.65rem] text-muted">
                      {bisqFieldLabel(field)}
                      <input
                        className={compactInputCls}
                        value={bisqFormValues[field] ?? ''}
                        readOnly={field === 'paymentMethodId'}
                        placeholder={field === 'salt' ? 'Optional account-age salt (hex)' : bisqAccountForm.fields[field]}
                        onChange={event => setBisqFormValues(current => ({ ...current, [field]: event.target.value }))}
                      />
                    </label>
                  ))}
                </div>
                <div className="flex justify-end gap-1.5">
                  <button type="button" className={compactButtonCls} onClick={resetBisqCreateForm}>Cancel</button>
                  <button
                    type="button"
                    className={compactPrimaryButtonCls}
                    disabled={!formCanReview}
                    onClick={() => {
                      setBisqPmError(null);
                      setBisqFormStep('review');
                    }}
                  >
                    Review payment account
                  </button>
                </div>
              </div>
            ) : null}
            {bisqAccountForm?.supported && bisqFormStep === 'review' ? (
              <div className="grid gap-2 rounded border border-border bg-surface p-2">
                <div className="text-[0.68rem] font-semibold text-text">Review before creating in Bisq</div>
                <dl className="grid gap-1 text-[0.65rem] sm:grid-cols-2">
                  {Object.entries(bisqFormValues).map(([field, value]) => (
                    <div key={field} className="min-w-0">
                      <dt className="text-muted">{bisqFieldLabel(field)}</dt>
                      <dd className="break-all text-text">{field === 'salt' && !value ? 'Generated by Bisq' : value || '—'}</dd>
                    </div>
                  ))}
                </dl>
                <div className="text-[0.6rem] text-yellow">
                  Nothing has been created yet. The next button is the only action that writes to the Bisq daemon.
                </div>
                <div className="flex flex-wrap justify-end gap-1.5">
                  <button type="button" className={compactButtonCls} disabled={creating} onClick={() => setBisqFormStep('edit')}>
                    Back to edit
                  </button>
                  <button
                    type="button"
                    className={compactPrimaryButtonCls}
                    disabled={creating}
                    onClick={() => { void confirmBisqPaymentAccount(); }}
                  >
                    {creating ? 'Creating…' : 'Create and link payment account'}
                  </button>
                </div>
              </div>
            ) : null}
          </div>
        ) : null}
        {bisqPmAccounts.length > 0 ? (
          <div className="grid gap-1.5 sm:grid-cols-2">
            {bisqPmAccounts.map(acct => {
              const busyKey = `saved-${acct.id}`;
              const mapKey = `map-${acct.id}`;
              const busy = bisqPmBusyKey === busyKey || bisqPmBusyKey === mapKey;
              return (
                <ResourceCard key={acct.id} title={acct.account_name} meta={`${bisqPaymentMethodLabel(acct.payment_method_id)}${acct.trade_currency ? ` · ${acct.trade_currency}` : ''}`}>
                  <div className="flex items-center justify-between gap-1.5">
                    {(() => {
                      if (bisqPmMappings === null) {
                        return <span className="text-[0.65rem] text-muted">Link status unavailable</span>;
                      }
                      const links = bisqPmMappings.filter(mapping => mapping.bisq_payment_account_id === acct.id);
                      return links.length > 0 ? (
                        <span className="text-[0.65rem] text-green">
                          Linked: {links.map(link => `${link.payment_method_name} ${link.currency}`).join(', ')}
                        </span>
                      ) : (
                        <span className="text-[0.65rem] text-yellow">Not linked to a payment method</span>
                      );
                    })()}
                    <button
                      type="button"
                      className={compactButtonCls}
                      disabled={busy || bisqPmLoading || creating || !selectedCatalogRow?.name}
                      onClick={() => runBisqAction(mapKey, async () => {
                        await upsertBisqPaymentAccountMapping({
                          payment_method_name: selectedCatalogRow!.name,
                          currency: selectedFiat,
                          bisq_payment_account_id: acct.id,
                          local_account_id: selectedCatalogRow?.account_id ?? undefined,
                        });
                      })}
                    >
                      Use for {selectedFiat} trades
                    </button>
                    <button
                      type="button"
                      className={`${compactButtonCls} text-red`}
                      disabled={busy || bisqPmLoading || creating}
                      onClick={() => runBisqAction(busyKey, async () => { await deleteBisqPaymentAccount(acct.id); })}
                    >
                      {busy ? 'Deleting…' : 'Delete'}
                    </button>
                  </div>
                </ResourceCard>
              );
            })}
          </div>
        ) : null}
        {bisqPmLoaded && bisqPmAccounts.length === 0 ? (
          <div className="text-[0.65rem] text-muted px-1">No payment accounts saved in Bisq 1 yet.</div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderCatalogMethodsSection = (account: TradingAccount) => {
    const category = account.category === 'Bank' || account.category === 'Fiat Transmitter'
      ? account.category
      : null;
    if (!category) return null;
    const linkedCount = paymentCatalogRows.filter(
      row => row.category === category && row.account_id === account.id,
    ).length;
    const open = openSectionsByAccount[account.id]?.catalogMethods ?? true;
    return (
      <CollapsibleSection
        title="Catalog methods"
        count={linkedCount}
        open={open}
        onToggle={() => toggleSection(account.id, 'catalogMethods')}
      >
        <CatalogMethodLinks
          category={category}
          targetId={account.id}
          accountIsActive={account.is_active}
          catalogRows={paymentCatalogRows}
          onCatalogUpdated={applyPaymentCatalogRows}
          onDeactivateAccount={async () => {
            await withReload(async () => {
              await updateAccount(account.id, {
                provider: account.provider,
                category: account.category,
                email: '***',
                password: '***',
                phone: '***',
                payment_tag: '***',
                is_active: false,
              });
            });
          }}
        />
      </CollapsibleSection>
    );
  };

  const renderBankAccountsSection = (account: TradingAccount) => {
    if (!isBankAccount(account)) return null;
    const draft = newBankAccountByAccount[account.id] ?? emptyBankAccountForm();
    const showNew = !!showNewFormByAccount[account.id]?.bankAccounts;
    const draftIbanError = draft.iban.trim() ? ibanFormatError(draft.iban) : null;
    return (
      <CollapsibleSection
        title="Bank Accounts"
        count={account.bank_accounts.length}
        open={!!openSectionsByAccount[account.id]?.bankAccounts}
        onToggle={() => toggleSection(account.id, 'bankAccounts')}
        actions={
          <button type="button" className={compactButtonCls} onClick={() => setShowNewForm(account.id, 'bankAccounts', !showNew)}>
            {showNew ? 'Cancel' : 'Add'}
          </button>
        }
      >
        {account.bank_accounts.map((ba: TradingBankAccount) => {
          const edit = editingBankAccountById[ba.id];
          const ownerField = `bank:${ba.id}:owner`;
          const bankSecrets = revealedAccountSecretsByAccount[account.id]?.bank_accounts.find(item => item.id === ba.id);
          const visibleBankFields = visibleAccountSecretsByAccount[account.id] ?? {};
          const form: BankAccountFormState = edit ?? {
            label: ba.label ?? '',
            owner_name: visibleBankFields[ownerField] ? bankSecrets?.owner_name ?? ba.owner_name : ba.owner_name,
            currency: ba.currency,
            country: ba.country ?? '',
            scheme: ba.scheme,
            iban: ba.details.iban ?? '',
            bic: ba.details.bic ?? '',
            is_active: ba.is_active,
          };
          const ibanError = form.iban.trim() ? ibanFormatError(form.iban) : null;
          return (
            <ResourceCard key={ba.id} title={ba.label ?? `Account #${ba.id}`}>
              {edit ? (
                <div className="grid gap-1.5">
                  <input className={compactInputCls} value={form.label} onChange={e => setEditingBankAccountById(prev => ({ ...prev, [ba.id]: { ...form, label: e.target.value } }))} placeholder="Label (optional)" />
                  <input className={compactInputCls} value={form.owner_name} onChange={e => setEditingBankAccountById(prev => ({ ...prev, [ba.id]: { ...form, owner_name: e.target.value } }))} placeholder="Owner name" />
                  <div className="grid gap-1.5 md:grid-cols-2">
                    <div className="grid gap-1">
                      <input className={compactInputCls} value={form.iban} onChange={e => setEditingBankAccountById(prev => ({ ...prev, [ba.id]: { ...form, iban: e.target.value } }))} placeholder="IBAN" />
                      {ibanError ? <span className="text-[0.65rem] text-red">{ibanError}</span> : null}
                    </div>
                    <input className={compactInputCls} value={form.bic} onChange={e => setEditingBankAccountById(prev => ({ ...prev, [ba.id]: { ...form, bic: e.target.value } }))} placeholder="BIC" />
                    <input className={compactInputCls} value={form.currency} onChange={e => setEditingBankAccountById(prev => ({ ...prev, [ba.id]: { ...form, currency: e.target.value.toUpperCase() } }))} placeholder="Currency (EUR)" />
                    <input className={compactInputCls} value={form.country} onChange={e => setEditingBankAccountById(prev => ({ ...prev, [ba.id]: { ...form, country: e.target.value.toUpperCase() } }))} placeholder="Country (DE)" />
                  </div>
                  <label className="flex items-center gap-2 text-xs text-muted">
                    <input type="checkbox" checked={form.is_active} onChange={e => setEditingBankAccountById(prev => ({ ...prev, [ba.id]: { ...form, is_active: e.target.checked } }))} />
                    Active
                  </label>
                  <div className="flex gap-1">
                    <button type="button" className={compactButtonCls} disabled={Boolean(ibanError)} onClick={() => withReload(async () => {
                      await updateBankAccount(ba.id, { ...form, scheme: 'iban_bic', details: { iban: form.iban, bic: form.bic }, label: form.label || null, country: form.country || null });
                      setEditingBankAccountById(prev => { const next = { ...prev }; delete next[ba.id]; return next; });
                    })}>Save</button>
                    <button type="button" className={compactButtonCls} onClick={() => setEditingBankAccountById(prev => { const next = { ...prev }; delete next[ba.id]; return next; })}>Cancel</button>
                  </div>
                </div>
              ) : (
                <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
                  <div className="flex items-center justify-between gap-2"><span className="text-text">Owner:</span><SecretField value={bankSecrets?.owner_name} visible={visibleBankFields[ownerField] === true} revealing={revealingCredentialsByAccount[account.id] === true} onToggle={() => void toggleAccountSecretReveal(account, ownerField)} copyable /></div>
                  {Object.keys(ba.details).map(detailKey => {
                    const detailField = `bank:${ba.id}:${detailKey}`;
                    const visible = visibleBankFields[detailField] === true;
                    return <div key={detailField} className="flex items-center justify-between gap-2"><span className="capitalize text-text">{detailKey.replace(/_/g, ' ')}:</span><SecretField value={bankSecrets?.details[detailKey]} visible={visible} revealing={revealingCredentialsByAccount[account.id] === true} onToggle={() => void toggleAccountSecretReveal(account, detailField)} copyable /></div>;
                  })}
                  <div><span className="text-text">Currency:</span> {ba.currency}{ba.country ? ` · ${ba.country}` : ''}</div>
                  <div><span className="text-text">Active:</span> {ba.is_active ? 'Yes' : 'No'}</div>
                  <div className="flex gap-1 mt-1 sm:col-span-2">
                    <button type="button" className={compactButtonCls} onClick={() => void startBankAccountEdit(account, ba)} disabled={revealingCredentialsByAccount[account.id] === true}>Edit</button>
                    <button type="button" className={`${compactButtonCls} text-red`} onClick={() => withReload(async () => { await deleteBankAccount(ba.id); })}>Del</button>
                  </div>
                </div>
              )}
            </ResourceCard>
          );
        })}
        {showNew ? (
          <ResourceCard title="New Bank Account">
            <div className="grid gap-1.5">
              <input className={compactInputCls} value={draft.label} onChange={e => setNewBankAccountByAccount(prev => ({ ...prev, [account.id]: { ...draft, label: e.target.value } }))} placeholder="Label (optional)" />
              <input className={compactInputCls} value={draft.owner_name} onChange={e => setNewBankAccountByAccount(prev => ({ ...prev, [account.id]: { ...draft, owner_name: e.target.value } }))} placeholder="Owner name" />
              <div className="grid gap-1.5 md:grid-cols-2">
                <div className="grid gap-1">
                  <input className={compactInputCls} value={draft.iban} onChange={e => setNewBankAccountByAccount(prev => ({ ...prev, [account.id]: { ...draft, iban: e.target.value } }))} placeholder="IBAN" />
                  {draftIbanError ? <span className="text-[0.65rem] text-red">{draftIbanError}</span> : null}
                </div>
                <input className={compactInputCls} value={draft.bic} onChange={e => setNewBankAccountByAccount(prev => ({ ...prev, [account.id]: { ...draft, bic: e.target.value } }))} placeholder="BIC" />
                <input className={compactInputCls} value={draft.currency} onChange={e => setNewBankAccountByAccount(prev => ({ ...prev, [account.id]: { ...draft, currency: e.target.value.toUpperCase() } }))} placeholder="Currency (EUR)" />
                <input className={compactInputCls} value={draft.country} onChange={e => setNewBankAccountByAccount(prev => ({ ...prev, [account.id]: { ...draft, country: e.target.value.toUpperCase() } }))} placeholder="Country (DE)" />
              </div>
              <label className="flex items-center gap-2 text-xs text-muted">
                <input type="checkbox" checked={draft.is_active} onChange={e => setNewBankAccountByAccount(prev => ({ ...prev, [account.id]: { ...draft, is_active: e.target.checked } }))} />
                Active
              </label>
            </div>
            <div className="mt-1.5 flex justify-end">
              <button type="button" className={compactButtonCls} disabled={Boolean(draftIbanError)} onClick={() => withReload(async () => {
                await createBankAccount(account.id, {
                  label: draft.label || null,
                  owner_name: draft.owner_name,
                  currency: draft.currency,
                  country: draft.country || null,
                  scheme: 'iban_bic',
                  details: { iban: draft.iban, bic: draft.bic },
                  is_active: draft.is_active,
                });
                setNewBankAccountByAccount(prev => ({ ...prev, [account.id]: emptyBankAccountForm() }));
                setShowNewForm(account.id, 'seeds', false);
              })}>Create</button>
            </div>
          </ResourceCard>
        ) : null}
        {account.bank_accounts.length === 0 && !showNew ? (
          <div className="text-[0.65rem] text-muted px-1">No bank accounts yet.</div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderAPIKeysSection = (account: TradingAccount) => {
    const draft = newAPIKeyByAccount[account.id] ?? { name: '', api_key: '', api_secret: '', passphrase: '', is_active: true };
    const profile = apiKeyFormProfile(account.provider);
    const open = !!openSectionsByAccount[account.id]?.apiKeys;
    const showNew = !!showNewFormByAccount[account.id]?.apiKeys;
    return (
      <CollapsibleSection
        title={profile.sectionTitle}
        count={account.api_keys.length}
        open={open}
        onToggle={() => toggleSection(account.id, 'apiKeys')}
        actions={
          <button type="button" className={compactButtonCls} onClick={() => setShowNewForm(account.id, 'apiKeys', !showNew)}>
            {showNew ? 'Cancel' : 'Add'}
          </button>
        }
      >
        {profile.helpText ? (
          <p className="text-[0.65rem] text-muted leading-relaxed px-1">{profile.helpText}</p>
        ) : null}
        {account.api_keys.map(key => {
          const edit = editingAPIKeyById[key.id];
          const secretKey = `api-key:${key.id}:key`;
          const secretSecret = `api-key:${key.id}:secret`;
          const secretPassphrase = `api-key:${key.id}:passphrase`;
          const revealedKey = revealedAccountSecretsByAccount[account.id]?.api_keys.find(item => item.id === key.id);
          const visibleSecrets = visibleAccountSecretsByAccount[account.id] ?? {};
          const form = edit ?? {
            name: key.name,
            api_key: key.api_key,
            api_secret: key.api_secret ?? '',
            passphrase: key.passphrase ?? '',
            is_active: key.is_active,
          };
          const itemTitle = profile.showName ? key.name : (key.name.trim() || profile.itemTitleFallback);
          return (
            <SecretItem
              key={key.id}
              forceOpen={!!edit}
              title={itemTitle}
              meta={key.is_active ? 'Active' : 'Inactive'}
              footer={(key.permissions && Object.keys(key.permissions).length > 0) || key.permission_check_error ? (
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="text-[0.65rem] text-text whitespace-nowrap">
                    Validation
                    {key.permissions_checked_at ? ` · checked ${formatDate(key.permissions_checked_at)}` : ''}
                  </span>
                  <APIKeyPermissionChips permissions={key.permissions ?? {}} />
                  {key.permission_check_error ? <span className="basis-full text-[0.65rem] text-red">{key.permission_check_error}</span> : null}
                </div>
              ) : null}
              flat
              actions={
                !edit ? (
                  <>
                    <button type="button" className={compactButtonCls} onClick={() => setEditingAPIKeyById(prev => ({ ...prev, [key.id]: form }))}>Edit</button>
                    <button type="button" className={`${compactButtonCls} text-red`} onClick={() => withReload(async () => { await deleteAPIKey(key.id); })}>Del</button>
                  </>
                ) : null
              }
            >
              {edit ? (
                <>
                  <div className="grid gap-1.5 md:grid-cols-2">
                    {profile.showName ? (
                      <input className={compactInputCls} value={form.name} onChange={e => setEditingAPIKeyById(prev => ({ ...prev, [key.id]: { ...form, name: e.target.value } }))} placeholder="Name" />
                    ) : null}
                    <label className={`flex items-center gap-2 text-xs text-muted ${!profile.showName ? 'md:col-span-2' : ''}`}>
                      <input type="checkbox" checked={form.is_active} onChange={e => setEditingAPIKeyById(prev => ({ ...prev, [key.id]: { ...form, is_active: e.target.checked } }))} />
                      Active
                    </label>
                    <label className="grid gap-1 text-xs text-muted md:col-span-2">
                      <span>{profile.keyLabel}</span>
                      <textarea className={textareaCls} value={form.api_key} onChange={e => setEditingAPIKeyById(prev => ({ ...prev, [key.id]: { ...form, api_key: e.target.value } }))} placeholder={profile.keyPlaceholder} />
                    </label>
                    {profile.showSecret ? (
                      <label className="grid gap-1 text-xs text-muted md:col-span-2">
                        <span>{profile.secretLabel}</span>
                        <textarea className={textareaCls} value={form.api_secret} onChange={e => setEditingAPIKeyById(prev => ({ ...prev, [key.id]: { ...form, api_secret: e.target.value } }))} placeholder={profile.secretPlaceholder ?? undefined} />
                        {pemInputNeedsNormalization(form.api_secret) ? <span className="text-[0.62rem] text-yellow" role="status">Contains escaped newlines (\n) as copied from JSON/env files — will be converted to real line breaks when saved.</span> : null}
                      </label>
                    ) : null}
                    {profile.showPassphrase ? (
                      <input className={`${compactInputCls} md:col-span-2`} value={form.passphrase} onChange={e => setEditingAPIKeyById(prev => ({ ...prev, [key.id]: { ...form, passphrase: e.target.value } }))} placeholder="Passphrase" />
                    ) : null}
                  </div>
                  <div className="mt-1.5 flex gap-1">
                    <button type="button" className={compactButtonCls} onClick={() => withReload(async () => {
                      await updateAPIKey(key.id, {
                        name: form.name,
                        api_key: form.api_key,
                        ...apiKeyPayloadExtras(profile, form),
                        is_active: form.is_active,
                      });
                      setEditingAPIKeyById(prev => { const next = { ...prev }; delete next[key.id]; return next; });
                    })}>Save</button>
                    <button type="button" className={compactButtonCls} onClick={() => setEditingAPIKeyById(prev => { const next = { ...prev }; delete next[key.id]; return next; })}>Cancel</button>
                  </div>
                </>
              ) : (
                <div className="grid gap-1 text-[0.65rem] text-muted">
                  <div className="grid gap-1.5 sm:grid-cols-2">
                    <div className="sm:col-span-2">
                      <SecretRevealValue
                        label={profile.keyLabel}
                        value={revealedKey?.api_key}
                        visible={visibleSecrets[secretKey] === true}
                        onToggle={() => void toggleAccountSecretReveal(account, secretKey)}
                        disabled={revealingCredentialsByAccount[account.id] === true}
                        revealLabel="API key"
                      />
                    </div>
                    {profile.showSecret && key.api_secret ? (
                      <SecretRevealValue
                        label={profile.secretLabel ?? 'API secret'}
                        value={revealedKey?.api_secret}
                        visible={visibleSecrets[secretSecret] === true}
                        onToggle={() => void toggleAccountSecretReveal(account, secretSecret)}
                        disabled={revealingCredentialsByAccount[account.id] === true}
                        revealLabel="API secret"
                      />
                    ) : null}
                    {profile.showPassphrase && key.passphrase ? (
                      <SecretRevealValue
                        label="Passphrase"
                        value={revealedKey?.passphrase}
                        visible={visibleSecrets[secretPassphrase] === true}
                        onToggle={() => void toggleAccountSecretReveal(account, secretPassphrase)}
                        disabled={revealingCredentialsByAccount[account.id] === true}
                        revealLabel="passphrase"
                      />
                    ) : null}
                  </div>
                  <div>Created {formatDate(key.created_at)} · Updated {formatDate(key.updated_at)}</div>
                </div>
              )}
            </SecretItem>
          );
        })}
        {showNew ? (
          <div className="grid gap-2 border-t border-border pt-2">
            <div className="text-xs font-semibold text-text">{profile.newTitle}</div>
            <div className="grid gap-1.5 md:grid-cols-2">
              {profile.showName ? (
                <input className={compactInputCls} value={draft.name} onChange={e => setNewAPIKeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, name: e.target.value } }))} placeholder="Name" />
              ) : null}
              <label className={`flex items-center gap-2 text-xs text-muted ${!profile.showName ? 'md:col-span-2' : ''}`}>
                <input type="checkbox" checked={draft.is_active} onChange={e => setNewAPIKeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, is_active: e.target.checked } }))} />
                Active
              </label>
              <label className="grid gap-1 text-xs text-muted md:col-span-2">
                <span>{profile.keyLabel}</span>
                <textarea className={textareaCls} value={draft.api_key} onChange={e => setNewAPIKeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, api_key: e.target.value } }))} placeholder={profile.keyPlaceholder} />
              </label>
              {profile.showSecret ? (
                <label className="grid gap-1 text-xs text-muted md:col-span-2">
                  <span>{profile.secretLabel}</span>
                  <textarea className={textareaCls} value={draft.api_secret} onChange={e => setNewAPIKeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, api_secret: e.target.value } }))} placeholder={profile.secretPlaceholder ?? undefined} />
                  {pemInputNeedsNormalization(draft.api_secret) ? <span className="text-[0.62rem] text-yellow" role="status">Contains escaped newlines (\n) as copied from JSON/env files — will be converted to real line breaks when saved.</span> : null}
                </label>
              ) : null}
              {profile.showPassphrase ? (
                <input className={`${compactInputCls} md:col-span-2`} value={draft.passphrase} onChange={e => setNewAPIKeyByAccount(prev => ({ ...prev, [account.id]: { ...draft, passphrase: e.target.value } }))} placeholder="Passphrase" />
              ) : null}
            </div>
            <div className="mt-1.5 flex justify-end">
              <button type="button" className={compactButtonCls} onClick={() => withReload(async () => {
                await createAPIKey(account.id, {
                  name: draft.name,
                  api_key: draft.api_key,
                  ...apiKeyPayloadExtras(profile, draft),
                  is_active: draft.is_active,
                });
                setNewAPIKeyByAccount(prev => ({ ...prev, [account.id]: { name: '', api_key: '', api_secret: '', passphrase: '', is_active: true } }));
                setShowNewForm(account.id, 'apiKeys', false);
              })}>{profile.createLabel.replace('Create ', '')}</button>
            </div>
          </div>
        ) : null}
        {!showNew && account.api_keys.length === 0 ? (
          <div className="text-[0.65rem] text-muted px-1">{profile.emptyMessage}</div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderHedgeInstrumentSelector = (account: TradingAccount) => {
    const exchange = cexPermissions?.exchanges.find(item =>
      item.account_id === account.id || item.exchange.trim().toLowerCase() === account.provider.trim().toLowerCase(),
    );
    const options = exchange?.supported_hedge_instruments ?? [];
    if (!exchange || options.length === 0) return null;

    const defaultSymbol = exchange.default_hedge_instrument || options.find(opt => opt.is_default)?.symbol || options[0].symbol;
    const activeSymbol = exchange.active_hedge_instrument || exchange.policy.hedge_instrument || defaultSymbol;
    const isOverridden = Boolean(exchange.policy.hedge_instrument) && exchange.policy.hedge_instrument !== defaultSymbol;
    const saving = cexPermissions?.updating === exchange.exchange;
    const saveError = hedgeInstrumentErrorByExchange[exchange.exchange] ?? null;

    const handleSelect = async (nextSymbol: string) => {
      if (!cexPermissions) return;
      setHedgeInstrumentErrorByExchange(prev => ({ ...prev, [exchange.exchange]: null }));
      try {
        const overrideValue = nextSymbol === defaultSymbol ? '' : nextSymbol;
        await cexPermissions.updatePolicy(exchange.exchange, {
          spot_enabled: exchange.policy.spot_enabled,
          hedge_enabled: exchange.policy.hedge_enabled,
          hedge_instrument: overrideValue,
        });
      } catch (err) {
        setHedgeInstrumentErrorByExchange(prev => ({
          ...prev,
          [exchange.exchange]: err instanceof Error ? err.message : 'Failed to update hedge instrument.',
        }));
      }
    };

    return (
      <div className="flex flex-col gap-1" data-testid={`hedge-instrument-control-${exchange.exchange}`}>
        <div className="flex flex-wrap items-center gap-2">
          <select
            aria-label={`${account.provider} futures hedge instrument`}
            className="rounded-md border border-border bg-bg px-2 py-1 text-xs text-text outline-none focus:border-accent disabled:cursor-not-allowed disabled:opacity-60"
            value={activeSymbol}
            disabled={saving || options.length <= 1}
            onChange={event => void handleSelect(event.target.value)}
          >
            {options.map(option => (
              <option key={option.symbol} value={option.symbol}>
                {option.symbol} — {option.label}{option.is_default ? ' (Default)' : ''}
              </option>
            ))}
          </select>
          {isOverridden ? (
            <button
              type="button"
              className={compactButtonCls}
              disabled={saving}
              onClick={() => void handleSelect(defaultSymbol)}
            >
              Reset to default ({defaultSymbol})
            </button>
          ) : (
            <span className="text-[0.65rem] text-muted">Using default</span>
          )}
          {saving ? <span className="text-[0.65rem] text-muted">Saving…</span> : null}
        </div>
        {saveError ? <span className="text-[0.65rem] text-red">{saveError}</span> : null}
      </div>
    );
  };

  const renderCexHedgingSection = (account: TradingAccount) => {
    const slice = cexDataByAccount[account.id]?.hedgePositions;
    const open = !!openSectionsByAccount[account.id]?.cexHedging;
    const positions = slice?.data;
    const activeCount = positions?.active.length ?? 0;
    const pastCount = positions?.past.length ?? 0;
    const instrumentSelector = renderHedgeInstrumentSelector(account);
    return (
      <CollapsibleSection
        title="Hedging"
        count={activeCount + pastCount || undefined}
        warn={!!slice?.error}
        open={open}
        onToggle={() => toggleCexSection(account, 'cexHedging')}
        actions={
          <button type="button" className={compactButtonCls} disabled={slice?.loading} onClick={() => void loadCexSection(account.id, 'cexHedging')}>
            {slice?.loading ? 'Refreshing…' : 'Refresh'}
          </button>
        }
      >
        {instrumentSelector ? (
          <div className="rounded border border-border/70 bg-bg/40 px-2.5 py-2 mb-1 grid gap-1">
            <span className="text-[0.6rem] font-medium uppercase tracking-wider text-muted">
              Futures hedge instrument
            </span>
            {instrumentSelector}
          </div>
        ) : null}
        <p className="text-[0.65rem] text-muted leading-relaxed px-1">
          Hedge positions linked to MM transactions for this exchange.
        </p>
        {renderCexSectionMessage(
          slice?.loading ?? false,
          slice?.error ?? null,
          'No hedge positions recorded yet.',
          !!positions && (positions.active.length > 0 || positions.past.length > 0),
          () => void loadCexSection(account.id, 'cexHedging'),
        )}
        {positions ? (
          <div className="grid gap-2">
            <div className="text-xs font-semibold text-text px-1">Active ({positions.active.length})</div>
            {positions.active.length > 0 ? (
              <div className="grid gap-1.5 sm:grid-cols-2">
                {positions.active.map(position => renderHedgePositionCard(position, 'Active'))}
              </div>
            ) : (
              <div className="text-[0.65rem] text-muted px-1">No active hedge positions.</div>
            )}
            <div className="text-xs font-semibold text-text px-1 pt-1">Past ({positions.past.length})</div>
            {positions.past.length > 0 ? (
              <div className="grid gap-1.5 sm:grid-cols-2">
                {positions.past.map(position => renderHedgePositionCard(position, 'Past'))}
              </div>
            ) : (
              <div className="text-[0.65rem] text-muted px-1">No past hedge positions.</div>
            )}
          </div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderCexSpotTradesSection = (account: TradingAccount) => {
    const slice = cexDataByAccount[account.id]?.spotTrades;
    const open = !!openSectionsByAccount[account.id]?.cexSpotTrades;
    const trades = slice?.data ?? [];
    return (
      <CollapsibleSection
        title="Spot Market Transactions"
        count={trades.length || undefined}
        warn={!!slice?.error}
        open={open}
        onToggle={() => toggleCexSection(account, 'cexSpotTrades')}
        actions={
          <button type="button" className={compactButtonCls} disabled={slice?.loading} onClick={() => void loadCexSection(account.id, 'cexSpotTrades')}>
            {slice?.loading ? 'Refreshing…' : 'Refresh'}
          </button>
        }
      >
        {renderCexSectionMessage(slice?.loading ?? false, slice?.error ?? null, 'No spot trades returned yet.', trades.length > 0, () => void loadCexSection(account.id, 'cexSpotTrades'))}
        {trades.length > 0 ? (
          <div className="grid gap-1.5 sm:grid-cols-2">
            {trades.map(trade => (
              <ResourceCard key={trade.trade_id} title={`${trade.trade_type} ${trade.trading_pair}`} meta={formatDate(trade.timestamp)}>
                <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
                  <div><span className="text-text">Price:</span> {formatTokenAmount(trade.price, 2)}</div>
                  <div><span className="text-text">Amount:</span> {formatTokenAmount(trade.amount)}</div>
                  <div><span className="text-text">Fee:</span> {formatTokenAmount(trade.fee, 8)}{trade.fee_asset ? ` ${trade.fee_asset}` : ''}</div>
                  <div><span className="text-text">Trade ID:</span> {trade.trade_id}</div>
                </div>
              </ResourceCard>
            ))}
          </div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderCexWithdrawalAddressesSection = (account: TradingAccount) => {
    const slice = cexDataByAccount[account.id]?.withdrawalAddresses;
    const open = !!openSectionsByAccount[account.id]?.cexWithdrawalAddresses;
    const addresses = slice?.data ?? [];
    return (
      <CollapsibleSection
        title="Withdrawal addresses"
        count={addresses.length || undefined}
        warn={!!slice?.error}
        open={open}
        onToggle={() => toggleCexSection(account, 'cexWithdrawalAddresses')}
        actions={
          <button type="button" className={compactButtonCls} disabled={slice?.loading} onClick={() => void loadCexSection(account.id, 'cexWithdrawalAddresses')}>
            {slice?.loading ? 'Refreshing…' : 'Refresh'}
          </button>
        }
      >
        <p className="text-[0.65rem] text-muted leading-relaxed px-1">
          Whitelisted BTC withdrawal addresses saved on the exchange, fetched with the account API keys.
        </p>
        {renderCexSectionMessage(slice?.loading ?? false, slice?.error ?? null, 'No whitelisted withdrawal addresses returned.', addresses.length > 0, () => void loadCexSection(account.id, 'cexWithdrawalAddresses'))}
        {addresses.length > 0 ? (
          <div className="grid">
            {addresses.map((entry, idx) => {
              const addressField = `cex-withdrawal:${entry.address}:${idx}`;
              const addressVisible = visibleAccountSecretsByAccount[account.id]?.[addressField] === true;
              return <div
                key={`${entry.address}-${idx}`}
                className="flex flex-wrap items-center justify-between gap-x-1.5 gap-y-0.5 px-1 py-1.5 text-[0.65rem] leading-tight border-b border-border/40 last:border-0"
              >
                {entry.label?.trim() ? (
                  <span className="max-w-[40%] truncate text-text" title={addressVisible ? entry.label : undefined}>{addressVisible ? entry.label : '••••••••'}</span>
                ) : null}
                <SecretField value={entry.address} visible={addressVisible} onToggle={() => toggleLocalSecretVisibility(account.id, addressField)} copyable />
                {entry.network ? <span className="text-muted/60">{entry.network}</span> : null}
                {entry.tag ? <span className="text-muted/60">tag:{addressVisible ? entry.tag : '••••••••'}</span> : null}
                {entry.whitelisted === false ? <span className="text-yellow">unverified</span> : null}
              </div>;
            })}
          </div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const renderCexFeesSection = (account: TradingAccount) => {
    const exchange = cexPermissions?.exchanges.find(item =>
      item.account_id === account.id || item.exchange.trim().toLowerCase() === account.provider.trim().toLowerCase(),
    );
    const snapshot = exchange?.fee_snapshot;
    const value = (entry: number | null | undefined) => entry == null ? '—' : `${entry}`;
    const percentValue = (entry: number | null | undefined) => entry == null ? '—' : `${entry * 100}`;
    const dateValue = (entry: string | null | undefined) => entry ? formatDate(entry) : '—';
    const fetchedAgo = formatRelativeTime(snapshot?.fetched_at);
	const feeComponents = [
	  ['spot', snapshot?.spot],
	  ['withdrawal', snapshot?.withdrawal],
	  ['hedge', snapshot?.hedge],
	] as const;
	const hasComponentStatus = feeComponents.some(([, status]) => status != null);
	const staleComponents = feeComponents.filter(([, status]) => status?.stale).map(([name]) => name);
    const feesSummaryParts = [
	  staleComponents.length > 0 ? `${staleComponents.join('/')} stale` : (!hasComponentStatus && snapshot?.stale ? 'stale' : null),
      snapshot?.last_error ? 'refresh error' : null,
      fetchedAgo ? `fetched ${fetchedAgo}` : null,
    ].filter(Boolean);
    return (
      <CollapsibleSection
        title="Fees"
        summary={feesSummaryParts.length > 0 ? feesSummaryParts.join(' · ') : undefined}
		warn={Boolean(snapshot && (staleComponents.length > 0 || !(snapshot.ask_available ?? snapshot.spot_available) || !(snapshot.bid_available ?? snapshot.spot_available))) || Boolean(cexPermissions?.error)}
        open={!!openSectionsByAccount[account.id]?.cexFees}
        onToggle={() => toggleSection(account.id, 'cexFees')}
        actions={
          <button type="button" className={compactButtonCls} disabled={cexPermissions?.loading} onClick={() => reloadCEXPermissions?.()}>
            {cexPermissions?.loading ? 'Refreshing…' : 'Refresh'}
          </button>
        }
      >
        <SectionState
          loading={cexPermissions?.loading ?? false}
          error={cexPermissions?.error ?? null}
          emptyMessage="No persisted fee policy found."
          hasData={!!snapshot}
          onRetry={() => reloadCEXPermissions?.()}
        />
        {snapshot ? (
          <div className="grid gap-1 text-xs text-muted sm:grid-cols-2">
            <div><span className="text-text">Spot taker fee (%):</span> {percentValue(snapshot.spot_taker_fee_percent)}</div>
            <div><span className="text-text">Withdrawal fee (BTC):</span> {value(snapshot.withdrawal_fee_btc)}</div>
            <div><span className="text-text">Futures open taker fee (%):</span> {percentValue(snapshot.futures_open_taker_fee_percent)}</div>
            <div><span className="text-text">Futures close taker fee (%):</span> {percentValue(snapshot.futures_close_taker_fee_percent)}</div>
            <div><span className="text-text">Futures funding fee (%):</span> {percentValue(snapshot.futures_funding_fee_percent)}</div>
            <div><span className="text-text">Futures funding interval (seconds):</span> {value(snapshot.futures_funding_interval_seconds)}</div>
            <div><span className="text-text">Fees fetched at:</span> {dateValue(snapshot.fetched_at)}</div>
            <div><span className="text-text">Fees last attempted at:</span> {dateValue(snapshot.last_attempted_at)}</div>
			<div><span className="text-text">Ask pricing:</span> {(snapshot.ask_available ?? snapshot.spot_available) ? 'ready' : 'unavailable'}</div>
			<div><span className="text-text">Bid pricing:</span> {(snapshot.bid_available ?? snapshot.spot_available) ? 'ready' : 'unavailable'}</div>
			{snapshot.withdrawal?.source ? <div><span className="text-text">Withdrawal source:</span> {snapshot.withdrawal.source}</div> : null}
			{feeComponents.map(([name, status]) => status?.stale || status?.last_error ? (
			  <div key={name} className={`break-words sm:col-span-2 ${status.last_error ? 'text-red' : 'text-amber-600'}`}>
				<span className="capitalize">{name}</span>: {status.last_error || `stale — last fetched ${dateValue(status.fetched_at)}`}
			  </div>
			) : null)}
            {!hasComponentStatus && snapshot.stale ? (
              <div className="text-amber-600 sm:col-span-2">
                Fees are stale — the last successful fetch is older than 1h.
              </div>
            ) : null}
			{!(snapshot.ask_available ?? snapshot.spot_available) ? (
			  <div className="text-red sm:col-span-2">Ask pricing is unavailable: no verified spot fee component.</div>
			) : null}
			{!(snapshot.bid_available ?? snapshot.spot_available) ? (
			  <div className="text-red sm:col-span-2">Bid pricing is unavailable: no verified withdrawal reserve.</div>
            ) : null}
            {snapshot.last_error ? (
              <div className="break-words text-red sm:col-span-2">
                <span className="text-text">Last refresh error:</span> {snapshot.last_error}
              </div>
            ) : null}
          </div>
        ) : null}
      </CollapsibleSection>
    );
  };

  const handleToggleNewAccountForm = () => {
    if (showNewAccountForm) {
      resetNewAccountForm();
    }
    setShowNewAccountForm(prev => !prev);
  };

  const handleSubtabSelect = (tab: AccountsSubview) => {
    setActiveTab(tab);
    if (showNewAccountForm && newAccount.category && tab !== 'communication') {
      const catIsPayment = isPaymentCategory(newAccount.category);
      if ((tab === 'payment') !== catIsPayment) {
        resetNewAccountForm();
      }
    }
  };

  const renderSelectedAccountDetail = (account: TradingAccount) => {
    const isEditingAccount = editingAccountId === account.id;
    const isPaymentAccount = isPaymentCategory(account.category || 'Uncategorized');
    const dexIdentity = showDexIdentitySections(account.provider);
    const isLocalWallet = isLocalWalletProvider(account.provider);
    const accountHealthMessage = healthMessageByAccount[account.id];
    const cexDepositSlice = cexDataByAccount[account.id]?.depositAddresses;
    const cexBalancesSlice = cexDataByAccount[account.id]?.balances;
    const cexMainnetDeposit = pickMainnetDepositAddress(cexDepositSlice?.data ?? []);
    const cexDepositField = cexMainnetDeposit ? `cex-deposit:${cexMainnetDeposit.address}` : '';
    const cexBalanceSummary = formatCexBalanceSummary(cexBalancesSlice?.data);
    const cexFeeExchange = isCexAccount(account)
      ? cexPermissions?.exchanges.find(item =>
          item.account_id === account.id || item.exchange.trim().toLowerCase() === account.provider.trim().toLowerCase(),
        )
      : undefined;
    const summaryView = buildAccountSummaryViewModel(account, paymentCatalogRows);
    const revealedCredentials = revealedCredentialsByAccount[account.id];
    const visibleCredentialFields = visibleCredentialFieldsByAccount[account.id] ?? {};
    const credentialsRevealing = revealingCredentialsByAccount[account.id] === true;

    // --- Overview tab: status badges, stat tiles, and a structured field list.
    const showCredentialRows = !isCexAccount(account)
      && !isLndWalletProvider(account.provider)
      && Boolean(account.email || account.password || account.phone || account.payment_tag);
    const overview = (
      <div className="grid gap-3">
        {isPaymentAccount || summaryView.catalogLinked || summaryView.capabilityBadges.length > 0 ? (
          <div className="flex flex-wrap gap-1.5">
            {summaryView.catalogLinked ? (
              <span className="rounded-full border border-green/40 bg-green/10 px-2 py-0.5 text-[0.68rem] font-medium text-green">
                Linked
              </span>
            ) : isPaymentAccount ? (
              <span className="rounded-full border border-red/40 bg-red/10 px-2 py-0.5 text-[0.68rem] font-medium text-red">
                Unlinked
              </span>
            ) : null}
            {summaryView.capabilityBadges.map(badge => (
              <span key={badge} className="rounded-full border border-border px-2 py-0.5 text-[0.68rem] text-muted">
                {badge}
              </span>
            ))}
          </div>
        ) : null}
        {isCexAccount(account) ? <AggregatedPermissionsRow apiKeys={account.api_keys} /> : null}
        {isPaymentAccount ? (
          <fieldset className="grid gap-1.5" disabled={savingNotificationChannelsByAccount[account.id]}>
            <legend className="text-[0.6rem] font-medium uppercase tracking-wider text-muted">
              Incoming payment notification channels
            </legend>
            <div className="flex flex-wrap gap-1.5">
              {([
                ['push', 'Push endpoint'],
                ['email', 'Email'],
              ] as const).map(([channel, label]) => {
                const checked = account.notification_channels?.includes(channel) ?? false;
                return (
                  <label
                    key={channel}
                    className={`inline-flex cursor-pointer items-center gap-1.5 rounded-full border px-2.5 py-1 text-[0.68rem] font-medium transition ${
                      checked
                        ? 'border-green/40 bg-green/10 text-green'
                        : 'border-border bg-bg text-muted hover:border-accent/40 hover:text-text'
                    }`}
                  >
                    <input
                      type="checkbox"
                      className="sr-only"
                      checked={checked}
                      onChange={event => void setNotificationChannel(account, channel, event.target.checked)}
                    />
                    {checked ? '✓ ' : ''}{label}
                  </label>
                );
              })}
              {savingNotificationChannelsByAccount[account.id] ? (
                <span className="self-center text-[0.65rem] text-muted">Saving…</span>
              ) : null}
            </div>
            <span className="text-[0.65rem] text-muted">
              Confirm each channel that can report an incoming payment for this account.
            </span>
          </fieldset>
        ) : null}
        <div className="grid grid-cols-2 gap-2 lg:grid-cols-3">
          {!isPaymentAccount ? <StatTile label="Last check" value={formatDate(account.last_health_check)} /> : null}
          {isBisq1Provider(account.provider) ? (
            <StatTile label="Bisq 1" value={serviceVersions?.bisq1 || 'Unavailable'} tone={serviceVersions?.bisq1 ? 'good' : 'bad'} />
          ) : null}
          {isBisq2Provider(account.provider) ? (
            <StatTile label="Bisq 2" value={serviceVersions?.bisq2 || 'Unavailable'} tone={serviceVersions?.bisq2 ? 'good' : 'bad'} />
          ) : null}
          {isLndWalletProvider(account.provider) ? (
            <StatTile label="LND" value={serviceVersions?.lnd || 'Unavailable'} tone={serviceVersions?.lnd ? 'good' : 'bad'} />
          ) : null}
          {isCexAccount(account) ? (
            <StatTile
              label="Balances"
              value={
                cexBalancesSlice?.loading && !cexBalanceSummary
                  ? 'Loading…'
                  : cexBalancesSlice?.error && !cexBalanceSummary
                    ? cexBalancesSlice.error
                    : cexBalanceSummary || (cexBalancesSlice && !cexBalancesSlice.loading ? 'No balances returned.' : '—')
              }
            />
          ) : null}
          {isCexAccount(account) ? (
            <StatTile
              label="Spot taker fee"
              value={
                cexFeeExchange?.fee_snapshot?.spot_taker_fee_percent != null
			  ? `${cexFeeExchange.fee_snapshot.spot_taker_fee_percent * 100}%`
                  : cexPermissions?.loading
                    ? 'Loading…'
                    : '—'
              }
            />
          ) : null}
          {isCexAccount(account) ? (
            <StatTile
              label="Deposit address"
              value={
                cexMainnetDeposit
                  ? 'Ready'
                  : cexDepositSlice?.loading
                    ? 'Loading…'
                    : cexDepositSlice && !cexDepositSlice.loading
                      ? 'Not set'
                      : '—'
              }
              tone={cexMainnetDeposit ? 'good' : cexDepositSlice && !cexDepositSlice.loading ? 'bad' : 'default'}
            />
          ) : null}
          {isCexAccount(account) && cexFeeExchange?.active_hedge_instrument ? (
            <StatTile
              label="Hedge instrument"
              value={
                cexFeeExchange.policy.hedge_instrument && cexFeeExchange.policy.hedge_instrument !== cexFeeExchange.default_hedge_instrument
                  ? cexFeeExchange.active_hedge_instrument
                  : `${cexFeeExchange.active_hedge_instrument} (default)`
              }
            />
          ) : null}
        </div>
        {showCredentialRows || isCexAccount(account) ? (
          <InfoRowList>
            {showCredentialRows ? (
              <>
                {account.email ? (
                  <InfoRow label="Email">
                    <SecretField
                      value={revealedCredentials?.email}
                      visible={visibleCredentialFields.email === true}
                      revealing={credentialsRevealing}
                      onToggle={() => void toggleCredentialReveal(account, 'email')}
                      copyable
                    />
                  </InfoRow>
                ) : null}
                {account.password ? (
                  <InfoRow label="Password">
                    <SecretField
                      value={revealedCredentials?.password}
                      visible={visibleCredentialFields.password === true}
                      revealing={credentialsRevealing}
                      onToggle={() => void toggleCredentialReveal(account, 'password')}
                      copyable
                    />
                  </InfoRow>
                ) : null}
                {account.phone ? (
                  <InfoRow label="Phone">
                    <SecretField
                      value={revealedCredentials?.phone}
                      visible={visibleCredentialFields.phone === true}
                      revealing={credentialsRevealing}
                      onToggle={() => void toggleCredentialReveal(account, 'phone')}
                      copyable
                    />
                  </InfoRow>
                ) : null}
                {account.payment_tag ? (
                  <InfoRow label="Payment Tag">
                    <SecretField
                      value={revealedCredentials?.payment_tag}
                      visible={visibleCredentialFields.payment_tag === true}
                      revealing={credentialsRevealing}
                      onToggle={() => void toggleCredentialReveal(account, 'payment_tag')}
                      copyable
                    />
                  </InfoRow>
                ) : null}
              </>
            ) : null}
            {isCexAccount(account) ? (
              <>
                <InfoRow label="BTC deposit address (mainnet)">
                  {cexDepositSlice?.loading && !cexMainnetDeposit ? (
                    <span className="text-muted">Loading…</span>
                  ) : cexDepositSlice?.error && !cexMainnetDeposit ? (
                    <span className="text-red">{cexDepositSlice.error}</span>
                  ) : cexMainnetDeposit ? (
                    <SecretField
                      value={cexMainnetDeposit.address}
                      visible={visibleAccountSecretsByAccount[account.id]?.[cexDepositField] === true}
                      onToggle={() => toggleLocalSecretVisibility(account.id, cexDepositField)}
                      copyable
                    />
                  ) : cexDepositSlice && !cexDepositSlice.loading ? (
                    <span className="text-muted">No BTC deposit address on this account yet.</span>
                  ) : (
                    <span className="text-muted">—</span>
                  )}
                </InfoRow>
                {cexFeeExchange?.supported_hedge_instruments && cexFeeExchange.supported_hedge_instruments.length > 0 ? (
                  <InfoRow label="Futures hedge instrument">
                    {renderHedgeInstrumentSelector(account)}
                  </InfoRow>
                ) : null}
              </>
            ) : null}
          </InfoRowList>
        ) : null}
      </div>
    );

    // --- Group the remaining sections into tabs by concern.
    const securityChildren: ReactNode[] = [];
    if (dexIdentity) {
      const totpNode = renderTOTPSection(account);
      if (totpNode) securityChildren.push(totpNode);
      const passkeyNode = renderPasskeysSection(account);
      if (passkeyNode) securityChildren.push(passkeyNode);
    }
    const seedsNode = renderSeedsSection(account);
    if (seedsNode) securityChildren.push(seedsNode);
    if (isBisqProvider(account.provider)) securityChildren.push(renderAccountFileSection(account));
    if (!isLocalWallet && !isBankAccount(account) && account.category !== 'Fiat Transmitter') {
      const apiKeyNode = renderAPIKeysSection(account);
      if (apiKeyNode) securityChildren.push(apiKeyNode);
    }

    const methodChildren: ReactNode[] = [];
    if (isBisq1Provider(account.provider)) {
      const savedMethodsNode = renderSavedPaymentMethodsSection(account);
      if (savedMethodsNode) methodChildren.push(savedMethodsNode);
    }
    const chatMethodsNode = chatExchangeForProvider(account.provider)
      ? renderChatPaymentMethodsSection(account)
      : null;
    if (chatMethodsNode) methodChildren.push(chatMethodsNode);
    const catalogNode = renderCatalogMethodsSection(account);
    if (catalogNode) methodChildren.push(catalogNode);
    const bankAccountsNode = renderBankAccountsSection(account);
    if (bankAccountsNode) methodChildren.push(bankAccountsNode);

    const exchangeChildren: ReactNode[] = [];
    if (isCexAccount(account)) {
      const withdrawalNode = renderCexWithdrawalAddressesSection(account);
      if (withdrawalNode) exchangeChildren.push(withdrawalNode);
      const feesNode = renderCexFeesSection(account);
      if (feesNode) exchangeChildren.push(feesNode);
      const hedgingNode = renderCexHedgingSection(account);
      if (hedgingNode) exchangeChildren.push(hedgingNode);
      const spotTradesNode = renderCexSpotTradesSection(account);
      if (spotTradesNode) exchangeChildren.push(spotTradesNode);
    }

    const walletChildren: ReactNode[] = [];
    if (isBisq1Provider(account.provider)) {
      walletChildren.push(<BisqWalletSection key={account.id} />);
    }
    if (isLndWalletProvider(account.provider)) {
      const backupNode = renderLNDBackupSection(account);
      if (backupNode) walletChildren.push(backupNode);
      const lightningNode = renderLightningManagementSection(account);
      if (lightningNode) walletChildren.push(lightningNode);
      const addressesNode = renderWalletAddressesSection(account);
      if (addressesNode) walletChildren.push(addressesNode);
    }

    const tabs: DetailTab[] = [{ id: 'overview', label: 'Overview', content: overview }];
    if (securityChildren.length > 0) {
      tabs.push({ id: 'security', label: 'Security', content: <div className="grid gap-2">{securityChildren}</div> });
    }
    if (methodChildren.length > 0) {
      tabs.push({ id: 'methods', label: 'Methods', content: <div className="grid gap-2">{methodChildren}</div> });
    }
    if (exchangeChildren.length > 0) {
      tabs.push({ id: 'exchange', label: 'Exchange data', content: <div className="grid gap-2">{exchangeChildren}</div> });
    }
    if (walletChildren.length > 0) {
      tabs.push({ id: 'wallet', label: 'Wallet', content: <div className="grid gap-2">{walletChildren}</div> });
    }

    return (
      <AccountDetailPane
        account={account}
        summaryView={summaryView}
        tabs={tabs}
        editor={
          isEditingAccount ? (
            <AccountEditor
              value={editingAccount}
              onChange={setEditingAccount}
              submitLabel="Save"
              compact
              submitDisabled={isLndWalletProvider(account.provider) && !editingAccount.password.trim()}
              showContactFields={showDexIdentitySections(account.provider)}
              showWalletPasswordOnly={isLndWalletProvider(account.provider)}
              onCancel={() => setEditingAccountId(null)}
              onSubmit={() =>
                withReload(async () => {
                  if (account.id > 0) {
                    await updateAccount(account.id, editingAccount);
                  } else {
                    await createAccount(editingAccount);
                  }
                  setEditingAccountId(null);
                })
              }
            />
          ) : undefined
        }
        healthMessage={isPaymentAccount ? undefined : accountHealthMessage}
        onDismissHealthMessage={isPaymentAccount ? undefined : () => dismissHealthMessage(account.id)}
        onToggleActive={() => withReload(async () => {
          const catalogLinked = paymentCatalogRows.some(row => row.account_id === account.id);
          const nextActive = !account.is_active;
          if (isPaymentAccount && nextActive && !catalogLinked) {
            throw new Error('Link a catalog method before activating this payment account');
          }
          await updateAccount(account.id, {
            provider: account.provider,
            category: account.category,
            // The account list masks secrets. Keep them unchanged while updating
            // only the activation flag.
            email: '***',
            password: '***',
            phone: '***',
            payment_tag: '***',
            is_active: nextActive,
          });
        })}
        onHealthCheck={!isPaymentAccount ? () => void triggerHealthCheck(account) : undefined}
        checkingHealth={checkingHealthByAccount[account.id] === true}
        canEdit={!isEditingAccount && (dexIdentity || isLndWalletProvider(account.provider))}
        onEdit={() => startAccountEdit(account)}
        canDelete={!isLocalWallet}
        onDelete={() => withReload(async () => { await deleteAccount(account.id); })}
      />
    );
  };

  return (
    <div className="h-full min-h-0 overflow-hidden">
      <div
        data-testid="trading-accounts-panel"
        className="h-full min-h-0 rounded-lg border border-border bg-surface p-3 flex flex-col gap-3 overflow-hidden"
      >
        <AccountsToolbar
          activeTab={activeTab}
          paymentAccountCount={paymentAccountCount}
          tradingAccountCount={tradingAccountCount}
          onSelectTab={handleSubtabSelect}
          showActions={activeTab !== 'communication'}
          showNewAccountForm={showNewAccountForm}
          onToggleNewAccount={handleToggleNewAccountForm}
          onRefresh={() => void load()}
        />

        {activeTab === 'communication' ? (
          <div className="grid min-h-0 flex-1 items-start gap-4 overflow-y-auto pr-1 xl:grid-cols-2">
            <TelegramBotSection />
            <PhonePushSetupSection />
          </div>
        ) : showNewAccountForm ? (
          <div className="grid gap-2 rounded-lg border border-border bg-bg p-3">
            <div className={`grid items-start gap-2 ${newAccount.category ? 'sm:grid-cols-[12rem_minmax(0,1fr)]' : ''}`}>
              <label className="grid min-w-0 gap-1 text-xs text-muted">
                <span>Category</span>
                <select
                  className={compactInputCls}
                  value={newAccount.category}
                  onChange={e => setNewAccount({ ...emptyAccountForm(), category: e.target.value })}
                >
                  <option value="" disabled hidden>Choose a category</option>
                  {activeTab === 'payment' ? (
                    <>
                      <option value="Fiat Transmitter">Fiat Transmitter</option>
                      <option value="Bank">Bank</option>
                      <option value="Wallet addresses">Wallet addresses</option>
                    </>
                  ) : (
                    <>
                      <option value="DEX">DEX</option>
                      <option value="CEX">CEX</option>
                    </>
                  )}
                </select>
              </label>
              {newAccount.category ? (
                <AccountEditor
                  value={newAccount}
                  onChange={next => {
                    if (next.provider !== newAccount.provider) {
                      setNewAccountAPIKey(emptyAPIKeyForm());
                    }
                    setNewAccount({ ...next, category: newAccount.category });
                  }}
                  submitLabel="Add New Account"
                  compact
                  groupedProviders
                  providerCategory={newAccount.category}
                  freeFormProvider={newAccount.category === 'Bank' || newAccount.category === 'Wallet addresses'}
                  showContactFields={newAccount.category === 'Bank' || showContactFieldsForProvider(newAccount.provider)}
                  submitDisabled={
                    !newAccount.provider
                    || (usesAPIKeysAtCreate(newAccount.provider) && (
                      !newAccountAPIKey.api_key.trim()
                      || (apiKeyFormProfile(newAccount.provider).showSecret && !newAccountAPIKey.api_secret.trim())
                    ))
                  }
                  extraContent={
                    usesAPIKeysAtCreate(newAccount.provider) ? (
                      <APIKeyDraftFields
                        provider={newAccount.provider}
                        value={newAccountAPIKey}
                        onChange={setNewAccountAPIKey}
                      />
                    ) : null
                  }
                  onSubmit={() =>
                    withReload(async () => {
                      const usesAPIKeys = usesAPIKeysAtCreate(newAccount.provider);
                      const created = await createAccount({
                        provider: newAccount.provider,
                        category: newAccount.category || undefined,
                        email: newAccount.email,
                        password: newAccount.password,
                        phone: newAccount.phone,
                        payment_tag: newAccount.payment_tag,
                      });
                      if (usesAPIKeys && newAccountAPIKey.api_key.trim()) {
                        const profile = apiKeyFormProfile(newAccount.provider);
                        await createAPIKey(created.id, {
                          name: newAccountAPIKey.name,
                          api_key: newAccountAPIKey.api_key,
                          ...apiKeyPayloadExtras(profile, newAccountAPIKey),
                          is_active: newAccountAPIKey.is_active,
                        });
                      }
                      resetNewAccountForm();
                      setShowNewAccountForm(false);
                    })
                  }
                />
              ) : null}
            </div>
          </div>
        ) : null}

        {activeTab !== 'communication' && error ? (
          <div className="rounded-lg border border-red/40 bg-red/10 px-3 py-2 text-sm text-red">{error}</div>
        ) : null}

        {activeTab === 'communication' ? null : (
          <div className="min-h-0 flex-1 overflow-y-auto pr-1 xl:overflow-hidden">
            {loading ? (
              <div className="rounded-lg border border-border bg-bg p-4 text-sm text-muted">Loading trading accounts…</div>
            ) : null}
            {!loading && accounts.length === 0 ? (
              <div className="rounded-lg border border-border bg-bg p-4 text-sm text-muted">No accounts yet.</div>
            ) : null}
            {!loading && accounts.length > 0 && activeGroups.length === 0 ? (
              <div className="rounded-lg border border-border bg-bg p-4 text-sm text-muted">
                {activeTab === 'payment' ? 'No payment accounts yet.' : 'No trading accounts yet.'}
              </div>
            ) : null}
            {!loading && activeGroups.length > 0 ? (
              <div className="grid min-h-full content-start gap-3 xl:h-full xl:grid-cols-[minmax(19rem,24rem)_minmax(0,1fr)] xl:gap-4">
                <div className="grid content-start gap-3 xl:min-h-0 xl:overflow-y-auto xl:pr-1">
                  <AccountsList
                    groups={activeGroups}
                    selectedAccountId={expandedId}
                    onSelectAccount={accountId => {
                      setExpandedId(accountId);
                      setDetailDrawerOpen(true);
                    }}
                    onReorderPaymentAccounts={activeTab === 'payment' ? reorderPaymentAccountList : undefined}
                    serviceVersions={serviceVersions}
                    showCategoryDividers={activeTab !== 'payment'}
                    paymentCatalogRows={paymentCatalogRows}
                  />
                </div>
                <div className="hidden xl:block xl:min-h-0 xl:overflow-y-auto xl:pl-1">
                  {selectedAccount ? (
                    renderSelectedAccountDetail(selectedAccount)
                  ) : (
                    <div className="rounded-lg border border-border bg-bg p-6 text-sm text-muted">
                      Select an account to inspect its details.
                    </div>
                  )}
                </div>
                {selectedAccount && detailDrawerOpen ? (
                  <div className="fixed inset-0 z-50 xl:hidden" role="dialog" aria-modal="true">
                    <button
                      type="button"
                      aria-label="Close account details"
                      className="absolute inset-0 bg-black/60"
                      onClick={() => setDetailDrawerOpen(false)}
                    />
                    <div className="absolute inset-y-0 right-0 flex w-full max-w-md flex-col border-l border-border bg-bg shadow-2xl">
                      <div className="flex items-center justify-between gap-2 border-b border-border px-3 py-2">
                        <button
                          type="button"
                          className={compactButtonCls}
                          onClick={() => setDetailDrawerOpen(false)}
                        >
                          ← Back to list
                        </button>
                        <span className="truncate text-xs font-semibold text-text">{selectedAccount ? buildAccountSummaryViewModel(selectedAccount, paymentCatalogRows).providerName : ''}</span>
                      </div>
                      <div className="min-h-0 flex-1 overflow-y-auto p-3">
                        {renderSelectedAccountDetail(selectedAccount)}
                      </div>
                    </div>
                  </div>
                ) : null}
              </div>
            ) : null}
          </div>
        )}
      </div>
    </div>
  );
}

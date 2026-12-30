import type { TradingAccount } from '../../types';
import { isHodlHodlProvider, isRobosatsProvider } from '../../features/trading/providerRegistry';
import { normalizePemInput } from '../../utils/pemInput';

/** Stands for a stored secret in every response. Sent back unchanged, it keeps the stored value. */
export const MASKED_SECRET = '***';

export const textareaCls =
  'w-full rounded-md border border-border bg-bg px-2 py-1.5 text-xs text-text outline-none focus:border-accent min-h-16';
export const compactInputCls =
  'w-full rounded-md border border-border bg-bg px-2 py-1.5 text-xs text-text outline-none focus:border-accent';
export const compactButtonCls =
  'rounded-md border border-border bg-bg px-2 py-1 text-xs font-medium text-text transition hover:bg-surface';
export const compactPrimaryButtonCls =
  'rounded-md border border-accent bg-accent/10 px-2 py-1 text-xs font-medium text-accent transition hover:bg-accent/20';
export const primaryButtonCls =
  'rounded-md border border-accent bg-accent/10 px-3 py-2 text-sm font-medium text-accent transition hover:bg-accent/20';

export function formatDate(value: string | null | undefined) {
  if (!value) return '—';
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? value : d.toLocaleString();
}

export function formatRelativeTime(value: string | null | undefined) {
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

export function formatAccountHeaderDate(value: string | null | undefined) {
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


export type APIKeyFormProfile = {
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

export function apiKeyFormProfile(provider: string): APIKeyFormProfile {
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

export function apiKeyPayloadExtras(profile: APIKeyFormProfile, form: APIKeyFormState) {
  return {
    api_secret: profile.showSecret ? normalizePemInput(form.api_secret).value || null : null,
    passphrase: profile.showPassphrase ? form.passphrase || null : null,
  };
}


export interface APIKeyFormState {
  name: string;
  api_key: string;
  api_secret: string;
  passphrase: string;
  is_active: boolean;
}

export function emptyAPIKeyForm(): APIKeyFormState {
  return { name: '', api_key: '', api_secret: '', passphrase: '', is_active: true };
}

export function isCexAccount(account: TradingAccount) {
  return account.category === 'CEX';
}

export function isBankAccount(account: TradingAccount) {
  return account.category === 'Bank';
}

export function formatFileSize(bytes: number) {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

export function truncateHash(sha256: string) {
  if (sha256.length <= 8) return sha256;
  return `${sha256.slice(0, 8)}…`;
}

export function truncatePubkey(pubkey: string) {
  const trimmed = pubkey.trim();
  if (trimmed.length <= 16) return trimmed;
  return `${trimmed.slice(0, 8)}…${trimmed.slice(-8)}`;
}

export function formatTokenAmount(value: number | undefined, digits = 8) {
  if (value == null || !Number.isFinite(value)) return '—';
  return value.toLocaleString(undefined, { maximumFractionDigits: digits });
}

export function formatSats(sats: number | undefined) {
  const value = sats ?? 0;
  if (value >= 100_000_000) {
    return `${(value / 100_000_000).toFixed(8)} BTC`;
  }
  return `${value.toLocaleString()} sats`;
}

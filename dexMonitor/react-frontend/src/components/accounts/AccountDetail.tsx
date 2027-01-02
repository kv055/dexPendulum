import { useState, type ReactNode } from 'react';
import * as DropdownMenu from '@radix-ui/react-dropdown-menu';
import * as Tabs from '@radix-ui/react-tabs';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { errorMessage } from '../../api/client';
import {
  chatExchangeForProvider,
  isBisq1Provider,
  isBisqProvider,
  isLndWalletProvider,
  isLocalWalletProvider,
  showDexIdentitySections,
} from '../../features/trading/providerRegistry';
import { cexDepositAddressesQuery, tradingAccountsQuery } from '../../shared/queries';
import { useAction } from '../../shared/queryClient';
import type { TradingAccount, TradingAccountKeyPermissionResult } from '../../types';
import { deleteAccount, fetchCexBalances, runAccountHealthCheck } from '../../utils/api';
import { EditAccountForm } from './AccountEditor';
import { AccountOverview } from './AccountOverview';
import { setAccountActive, useAccountsPanel, useSave, useViewState } from './accountsPanel';
import { compactButtonCls, compactPrimaryButtonCls, formatAccountHeaderDate, isBankAccount, isCexAccount } from './accountFormat';
import { summarizeAccount, type AccountSummary } from './accountSummary';
import { HealthBadge } from './accountUi';
import { BisqAccountFileSection, BisqPaymentMethodsSection } from './BisqPaymentMethodsSection';
import { BisqWalletSection } from './BisqWalletSection';
import { CatalogMethodsSection } from './CatalogMethodsSection';
import { cexData, useAccountExchange } from './cexData';
import { CexFeesSection, CexHedgingSection, CexSpotTradesSection, CexWithdrawalAddressesSection } from './CexSections';
import { ChatTemplatesSection } from './ChatTemplatesSection';
import { APIKeysSection, BankAccountsSection, PasskeysSection, SeedsSection, TOTPSection } from './CredentialSections';
import { LndWalletSections } from './LndWalletSections';

type HealthMessage = {
  message: string;
  healthy: boolean | null;
  keys?: TradingAccountKeyPermissionResult[];
};

/** Leaves out the per-key details, which the permission chips already show. */
function healthCheckDisplayMessage({ message, keys }: HealthMessage, apiKeys: TradingAccount['api_keys']) {
  if (!keys?.length && !apiKeys.some(key => key.permissions && Object.keys(key.permissions).length > 0)) return message;
  const validatedMarker = ' validated.';
  const markerIndex = message.indexOf(validatedMarker);
  if (markerIndex >= 0) return message.slice(0, markerIndex + validatedMarker.length);
  const keyDetailIndex = message.indexOf(' key "');
  return keyDetailIndex >= 0 ? message.slice(0, keyDetailIndex) : message;
}

function providerInitials(name: string) {
  const words = name.split(/[\s_-]+/).filter(Boolean);
  if (words.length === 0) return '?';
  if (words.length === 1) return words[0].slice(0, 2).toUpperCase();
  return (words[0][0] + words[1][0]).toUpperCase();
}

function headerTint(account: TradingAccount, isPayment: boolean) {
  if (isCexAccount(account)) return 'from-amber-500/15 via-amber-500/5 to-transparent';
  if (isLndWalletProvider(account.provider)) return 'from-blue/15 via-blue/5 to-transparent';
  if (isPayment) return 'from-green/15 via-green/5 to-transparent';
  return 'from-purple/15 via-purple/5 to-transparent';
}

export function AccountDetail({ account }: { account: TradingAccount }) {
  const { catalog } = useAccountsPanel();
  const summary = summarizeAccount(account, catalog);
  const isCex = isCexAccount(account);
  const isLocalWallet = isLocalWalletProvider(account.provider);
  const dexIdentity = showDexIdentitySections(account.provider);
  const isBisq1 = isBisq1Provider(account.provider);
  const isLnd = isLndWalletProvider(account.provider);
  const isFiatTransmitter = account.category === 'Fiat Transmitter';
  const { save } = useSave(account.id);
  const { save: remove } = useSave(account.id);
  const [editing, setEditing] = useViewState(`${account.id}:edit`, false);
  const [tab, setTab] = useState('overview');
  const { healthMessage, setHealthMessage, checkHealth, checkingHealth } = useHealthCheck(account);
  const depositAddresses = cexData(useQuery({ ...cexDepositAddressesQuery(account.id), enabled: isCex }));
  const balances = cexData(useQuery({
    queryKey: ['cex-balances', account.id],
    queryFn: () => fetchCexBalances(account.id),
    enabled: isCex,
  }));

  const tabs: { id: string; label: string; content: ReactNode }[] = [{
    id: 'overview',
    label: 'Overview',
    content: <AccountOverview account={account} summary={summary} depositAddresses={depositAddresses} balances={balances} />,
  }];
  const addTab = (id: string, label: string, sections: ReactNode) => tabs.push({ id, label, content: <div className="grid gap-2">{sections}</div> });
  const showsSeeds = dexIdentity && !isCex && !isBankAccount(account) && !isFiatTransmitter;
  const showsAPIKeys = !isLocalWallet && !isBankAccount(account) && !isFiatTransmitter;
  if (dexIdentity || isBisqProvider(account.provider) || showsAPIKeys) {
    addTab('security', 'Security', (
      <>
        {dexIdentity ? <TOTPSection account={account} /> : null}
        {dexIdentity ? <PasskeysSection account={account} /> : null}
        {showsSeeds ? <SeedsSection account={account} /> : null}
        {isBisqProvider(account.provider) ? <BisqAccountFileSection account={account} /> : null}
        {showsAPIKeys ? <APIKeysSection account={account} /> : null}
      </>
    ));
  }
  if (isBisq1 || chatExchangeForProvider(account.provider) || isBankAccount(account) || isFiatTransmitter) {
    addTab('methods', 'Methods', (
      <>
        {isBisq1 ? <BisqPaymentMethodsSection account={account} /> : null}
        <ChatTemplatesSection account={account} />
        {isBankAccount(account) || isFiatTransmitter ? <CatalogMethodsSection account={account} /> : null}
        {isBankAccount(account) ? <BankAccountsSection account={account} /> : null}
      </>
    ));
  }
  if (isCex) {
    addTab('exchange', 'Exchange data', (
      <>
        <CexWithdrawalAddressesSection account={account} />
        <CexFeesSection account={account} />
        <CexHedgingSection account={account} />
        <CexSpotTradesSection account={account} />
      </>
    ));
  }
  if (isBisq1 || isLnd) {
    addTab('wallet', 'Wallet', (
      <>
        {isBisq1 ? <BisqWalletSection /> : null}
        {isLnd ? <LndWalletSections account={account} /> : null}
      </>
    ));
  }
  const activeTab = tabs.find(({ id }) => id === tab) ?? tabs[0];

  return (
    <div data-testid="account-detail-pane" className="overflow-hidden rounded-xl border border-border bg-bg shadow-sm">
      <div className={`relative overflow-hidden border-b border-border bg-linear-to-r ${headerTint(account, summary.isPayment)}`}>
        <div className="pointer-events-none absolute -right-8 -top-12 h-28 w-28 rounded-full bg-white/5 blur-2xl" />
        <div className="relative p-4 pb-3">
          <div className="flex flex-wrap items-start gap-3">
            <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg border border-border bg-surface text-sm font-bold text-accent">
              {providerInitials(summary.name)}
            </div>
            <div className="min-w-0">
              <h4 className="text-base font-semibold text-text">{summary.name}</h4>
              <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                <span className="rounded-full border border-border bg-surface px-2 py-0.5 text-[0.68rem] text-muted">
                  {summary.category}
                </span>
                {!summary.isPayment ? <HealthBadge account={account} /> : null}
              </div>
            </div>
            <div className="ml-auto flex flex-wrap items-center gap-2">
              {summary.isPayment || isCex ? (
                <ActiveSwitch account={account} summary={summary} onToggle={() => save(() => setAccountActive(account, !account.is_active))} />
              ) : null}
              {!summary.isPayment ? (
                <button type="button" className={compactPrimaryButtonCls} disabled={checkingHealth} onClick={checkHealth}>
                  {checkingHealth ? 'Checking…' : 'Healthcheck'}
                </button>
              ) : null}
              {!editing && (dexIdentity || isLnd) ? (
                <button type="button" className={compactButtonCls} onClick={() => setEditing(true)}>
                  Edit
                </button>
              ) : null}
              {!isLocalWallet ? <MoreActions onDelete={() => remove(() => deleteAccount(account.id))} /> : null}
            </div>
          </div>
          <div className="mt-2 text-[0.68rem] text-muted">
            Created {formatAccountHeaderDate(account.created_at)} · Updated {formatAccountHeaderDate(account.updated_at)}
          </div>
        </div>
      </div>
      {!summary.isPayment && healthMessage ? (
        <div className={`flex items-start gap-2 border-b border-border px-4 py-2 ${healthMessage.healthy ? 'bg-green/5' : 'bg-red/5'}`}>
          <p className={`min-w-0 flex-1 text-xs leading-relaxed ${healthMessage.healthy ? 'text-green' : 'text-red'}`}>
            {healthCheckDisplayMessage(healthMessage, account.api_keys)}
          </p>
          <button
            type="button"
            className={`${compactButtonCls} shrink-0 px-1.5 ${healthMessage.healthy ? 'text-green' : 'text-red'}`}
            aria-label="Dismiss health check message"
            onClick={() => setHealthMessage(null)}
          >
            ✕
          </button>
        </div>
      ) : null}
      {editing ? (
        <div className="border-b border-border bg-surface/40 p-3">
          <EditAccountForm key={account.id} account={account} onClose={() => setEditing(false)} />
        </div>
      ) : (
        <Tabs.Root value={activeTab.id} onValueChange={setTab}>
          {tabs.length > 1 ? (
            <div className="border-b border-border px-3 pt-3">
              <Tabs.List className="flex shrink-0 gap-0.5 overflow-x-auto rounded-lg border border-border bg-bg p-0.5">
                {tabs.map(({ id, label }) => (
                  <Tabs.Trigger
                    key={id}
                    value={id}
                    data-testid={`account-detail-tab-${id}`}
                    className="min-w-0 shrink-0 rounded-md px-2.5 py-1 text-[0.7rem] font-medium transition data-[state=active]:bg-accent/10 data-[state=active]:text-accent data-[state=active]:shadow-sm data-[state=inactive]:text-muted data-[state=inactive]:hover:bg-surface data-[state=inactive]:hover:text-text"
                  >
                    {label}
                  </Tabs.Trigger>
                ))}
              </Tabs.List>
            </div>
          ) : null}
          <Tabs.Content key={account.id} value={activeTab.id} className="grid gap-2 p-3">{activeTab.content}</Tabs.Content>
        </Tabs.Root>
      )}
    </div>
  );
}

function useHealthCheck(account: TradingAccount) {
  const queryClient = useQueryClient();
  const { setError } = useAccountsPanel();
  const { permissions } = useAccountExchange(account);
  const [healthMessage, setHealthMessage] = useViewState<HealthMessage | null>(`${account.id}:health`, null);
  const [, setKeysOpen] = useViewState(`${account.id}:apiKeys`, false);
  const check = useAction();
  const checkHealth = () => check.run(async () => {
    setError(null);
    try {
      const { account: checked, message, healthy, keys } = await runAccountHealthCheck(account.id);
      queryClient.setQueryData(tradingAccountsQuery.queryKey, accounts => accounts?.map(item => (item.id === checked.id ? checked : item)));
      permissions?.reload();
      setHealthMessage({ message, healthy, keys });
      if (keys?.length && account.api_keys.length > 0) setKeysOpen(true);
    } catch (error) {
      setHealthMessage({ message: errorMessage(error, 'Health check failed'), healthy: false });
    }
  }, account.id);
  return { healthMessage, setHealthMessage, checkHealth, checkingHealth: check.busyKey === account.id };
}

function ActiveSwitch({ account, summary, onToggle }: { account: TradingAccount; summary: AccountSummary; onToggle: () => void }) {
  const { active, isPayment, linked, name } = summary;
  const verb = active ? 'Deactivate' : 'Activate';
  return (
    <>
      <button
        type="button"
        role="switch"
        aria-checked={active}
        aria-label={`${verb} ${name}`}
        title={
          isPayment && !linked
            ? 'Link a catalog method before activating this payment account'
            : `${verb} ${isPayment ? 'payment method' : 'trading account'}`
        }
        // An unlinked account that is still active can only be switched off.
        disabled={isPayment && !linked && !account.is_active}
        className={`relative inline-flex h-6 w-11 items-center rounded-full border transition disabled:cursor-not-allowed disabled:opacity-50 ${active ? 'border-green/50 bg-green/20' : 'border-border bg-border/50'}`}
        onClick={onToggle}
      >
        <span className={`inline-block h-4 w-4 rounded-full bg-text transition-transform ${active ? 'translate-x-6' : 'translate-x-1'}`} />
      </button>
      <span className={`text-xs font-medium ${active ? 'text-green' : 'text-muted'}`}>{active ? 'Active' : 'Inactive'}</span>
    </>
  );
}

function MoreActions({ onDelete }: { onDelete: () => void }) {
  const [confirming, setConfirming] = useState(false);
  // Stays open, with the focus on the menu while its items change.
  const showConfirmation = (show: boolean) => (event: Event) => {
    event.preventDefault();
    (event.currentTarget as HTMLElement).closest<HTMLElement>('[role=menu]')?.focus();
    setConfirming(show);
  };
  return (
    <DropdownMenu.Root modal={false} onOpenChange={() => setConfirming(false)}>
      <DropdownMenu.Trigger
        aria-label="More actions"
        title="More actions"
        className="inline-flex h-7 w-7 items-center justify-center rounded-md border border-border bg-bg text-muted transition hover:bg-surface hover:text-text"
      >
        <svg viewBox="0 0 24 24" fill="currentColor" className="h-4 w-4" aria-hidden="true">
          <circle cx="5" cy="12" r="1.6" />
          <circle cx="12" cy="12" r="1.6" />
          <circle cx="19" cy="12" r="1.6" />
        </svg>
      </DropdownMenu.Trigger>
      <DropdownMenu.Portal>
        <DropdownMenu.Content align="end" sideOffset={4} className="z-[60] w-48 rounded-lg border border-border bg-surface p-1 shadow-xl">
          {confirming ? (
            <div className="grid gap-1 p-1">
              <p className="text-[0.65rem] leading-relaxed text-muted">
                Delete this account permanently? This cannot be undone.
              </p>
              <DropdownMenu.Item
                className="w-full cursor-pointer rounded-md border border-red/40 bg-red/10 px-2 py-1 text-center text-xs font-medium text-red transition data-[highlighted]:bg-red/20"
                onSelect={onDelete}
              >
                Confirm delete
              </DropdownMenu.Item>
              <DropdownMenu.Item className={`${compactButtonCls} w-full cursor-pointer text-center data-[highlighted]:bg-surface`} onSelect={showConfirmation(false)}>
                Cancel
              </DropdownMenu.Item>
            </div>
          ) : (
            <DropdownMenu.Item
              className="w-full cursor-pointer rounded-md px-2 py-1.5 text-left text-xs font-medium text-red transition data-[highlighted]:bg-red/10"
              onSelect={showConfirmation(true)}
            >
              Delete account…
            </DropdownMenu.Item>
          )}
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
  );
}

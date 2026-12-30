import { useEffect, useMemo, useState, useSyncExternalStore } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import * as Tabs from '@radix-ui/react-tabs';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { errorMessage } from '../api/client';
import { LND_WALLET_PROVIDER, TRADING_CATEGORIES, isLndWalletProvider, isPaymentCategory } from '../features/trading/providerRegistry';
import { lndWalletQuery, paymentMethodsQuery, tradingAccountsQuery } from '../shared/queries';
import type { PaymentMethodRow, TradingAccount } from '../types';
import { fetchServiceVersions, reorderPaymentAccounts } from '../utils/api';
import { AccountDetail } from './accounts/AccountDetail';
import { NewAccountForm } from './accounts/AccountEditor';
import { compactButtonCls, compactPrimaryButtonCls } from './accounts/accountFormat';
import { AccountsList, type AccountGroup } from './accounts/AccountsList';
import { AccountsPanelContext, newAccountDraftKey, PANEL_DATA_KEY, useRevealedSecrets, type AccountsPanelContextValue } from './accounts/accountsPanel';
import { summarizeAccount } from './accounts/accountSummary';
import { PhonePushSetupSection } from './PhonePushSetupSection';
import { TelegramBotSection } from './TelegramBotSection';

const TAB_STORAGE_KEY = 'tradingAccounts.activeTab';
const TABS = ['payment', 'trading', 'communication'] as const;
type Tab = typeof TABS[number];

function storedTab(): Tab {
  const stored = window.localStorage.getItem(TAB_STORAGE_KEY);
  return TABS.find(tab => tab === stored) ?? 'payment';
}

function storeTab(tab: Tab) {
  try {
    window.localStorage.setItem(TAB_STORAGE_KEY, tab);
  } catch {
    // ignore storage errors (private mode, quota, etc.)
  }
}

const NO_ACCOUNTS: TradingAccount[] = [];
const NO_METHODS: PaymentMethodRow[] = [];

function placeholderAccount(provider: string, category: string, id: number): TradingAccount {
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

/** The built-in services always have an entry, even before their account is stored. */
function withInfrastructureAccounts(accounts: TradingAccount[]): TradingAccount[] {
  const missing = [
    placeholderAccount('Bisq', 'DEX', -1),
    placeholderAccount('Bisq2', 'DEX', -2),
    placeholderAccount(LND_WALLET_PROVIDER, 'Internal Infrastructure', 0),
  ].filter(({ provider }) => !accounts.some(account => account.provider.trim().toLowerCase() === provider.toLowerCase()));
  return [
    // 'Internal Infrastructure' is not stored in the DB (not in the CHECK constraint),
    // so force it on any LND wallet row that comes back with the wrong category.
    ...accounts.map(account => (isLndWalletProvider(account.provider) ? { ...account, category: 'Internal Infrastructure' } : account)),
    ...missing,
  ];
}

function groupAccounts(accounts: TradingAccount[]): Record<'payment' | 'trading', AccountGroup[]> {
  const payment = accounts
    .filter(account => isPaymentCategory(account.category || 'Uncategorized'))
    .sort((a, b) => a.payment_priority - b.payment_priority || a.provider.localeCompare(b.provider));
  return {
    payment: payment.length > 0 ? [{ category: 'Payment accounts', accounts: payment }] : [],
    trading: TRADING_CATEGORIES
      .map(category => ({ category, accounts: accounts.filter(account => (account.category || 'Uncategorized') === category) }))
      .filter(group => group.accounts.length > 0),
  };
}

const membersOf = (groups: AccountGroup[]) => groups.flatMap(group => group.accounts);

// Tailwind's `xl`: from here on the details stand next to the list instead of in a drawer.
const wideQuery = () => window.matchMedia('(min-width: 80rem)');
function subscribeToWidth(onChange: () => void) {
  const query = wideQuery();
  query.addEventListener('change', onChange);
  return () => query.removeEventListener('change', onChange);
}

export function TradingAccountsPanel() {
  const queryClient = useQueryClient();
  const [tab, setTab] = useState(storedTab);
  const [selectedID, setSelectedID] = useState<number | null>(null);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [adding, setAdding] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [view, setView] = useState<Record<string, unknown>>({});
  const [drafts] = useState(() => new Map<string, unknown>());
  const secrets = useRevealedSecrets(setError);
  const isWide = useSyncExternalStore(subscribeToWidth, () => wideQuery().matches);

  const accountsQuery = useQuery({ ...tradingAccountsQuery, select: withInfrastructureAccounts });
  const accounts = accountsQuery.data ?? NO_ACCOUNTS;
  const catalog = useQuery(paymentMethodsQuery).data ?? NO_METHODS;
  const versionsQuery = useQuery({ queryKey: ['service-versions'], queryFn: () => fetchServiceVersions(), enabled: tab === 'trading' });
  const serviceVersions = (versionsQuery.error ? null : versionsQuery.data) ?? null;
  const loading = accountsQuery.isFetching && !accountsQuery.data;
  const shownError = error ?? (accountsQuery.error && !accountsQuery.isFetching ? errorMessage(accountsQuery.error, 'Failed to load trading accounts') : null);

  useEffect(() => () => queryClient.removeQueries({ queryKey: [PANEL_DATA_KEY] }), [queryClient]);

  const groups = useMemo(() => groupAccounts(accounts), [accounts]);
  const counts = { payment: membersOf(groups.payment).length, trading: membersOf(groups.trading).length };
  const activeGroups = tab === 'communication' ? [] : groups[tab];
  const activeAccounts = membersOf(activeGroups);
  const selected = activeAccounts.find(account => account.id === selectedID) ?? activeAccounts[0];

  const context = useMemo((): AccountsPanelContextValue => ({
    accounts,
    catalog,
    serviceVersions,
    setError,
    reload: () => {
      for (const queryKey of [['cex-deposit-addresses'], ['cex-balances'], lndWalletQuery.queryKey]) {
        void queryClient.invalidateQueries({ queryKey });
      }
      return Promise.all([tradingAccountsQuery.queryKey, paymentMethodsQuery.queryKey].map(queryKey => queryClient.invalidateQueries({ queryKey })));
    },
    secrets,
    view,
    setView,
    drafts,
  }), [accounts, catalog, serviceVersions, secrets, view, drafts, queryClient]);

  const selectTab = (next: Tab) => {
    if (tab !== 'communication') setSelectedID(selected?.id ?? null);
    setTab(next);
    storeTab(next);
  };

  const reorder = async (fromID: number, toID: number) => {
    const order = activeAccounts.map(account => account.id);
    const [from, to] = [order.indexOf(fromID), order.indexOf(toID)];
    if (from < 0 || to < 0) return;
    order.splice(to, 0, ...order.splice(from, 1));
    queryClient.setQueryData(tradingAccountsQuery.queryKey, current => current?.map(account => (
      order.includes(account.id) ? { ...account, payment_priority: order.indexOf(account.id) + 1 } : account
    )));
    try {
      await reorderPaymentAccounts(order);
    } catch (cause) {
      setError(errorMessage(cause, 'Failed to save payment account order'));
      await context.reload();
    }
  };

  const tabLabels: Record<Tab, { label: string; count: number; heading: string }> = {
    payment: { label: 'Payments', count: counts.payment, heading: `${counts.payment} payment account${counts.payment === 1 ? '' : 's'}` },
    trading: { label: 'Trading', count: counts.trading, heading: `${counts.trading} trading account${counts.trading === 1 ? '' : 's'}` },
    communication: { label: 'Communication', count: 2, heading: 'Telegram gateway' },
  };
  const messageCls = 'rounded-lg border border-border bg-bg p-4 text-sm text-muted';

  return (
    <AccountsPanelContext value={context}>
      <Tabs.Root
        value={tab}
        onValueChange={value => selectTab(value as Tab)}
        data-testid="trading-accounts-panel"
        className="h-full min-h-0 rounded-lg border border-border bg-surface p-3 flex flex-col gap-3 overflow-hidden"
      >
        <div className="flex flex-wrap items-center gap-2">
          <div className="min-w-0 mr-auto">
            <h3 className="text-[0.65rem] uppercase tracking-widest font-semibold text-muted">Trading Accounts</h3>
            <p className="mt-1 text-xs text-muted">{tabLabels[tab].heading}</p>
          </div>
          <Tabs.List className="flex shrink-0 gap-0.5 rounded-lg border border-border bg-bg p-0.5">
            {TABS.map(id => (
              <Tabs.Trigger
                key={id}
                value={id}
                className="min-w-0 rounded-md px-2 py-1 text-[0.7rem] font-medium transition data-[state=active]:bg-accent/10 data-[state=active]:text-accent data-[state=active]:shadow-sm data-[state=inactive]:text-muted data-[state=inactive]:hover:bg-surface data-[state=inactive]:hover:text-text"
              >
                <span className="truncate">{tabLabels[id].label}</span>
                <span className="ml-1 text-[0.65rem] opacity-70">{tabLabels[id].count}</span>
              </Tabs.Trigger>
            ))}
          </Tabs.List>
          {tab !== 'communication' ? (
            <div className="flex flex-wrap gap-1.5">
              <button
                type="button"
                className={compactPrimaryButtonCls}
                onClick={() => {
                  drafts.delete(newAccountDraftKey(tab));
                  setAdding(!adding);
                }}
              >
                {adding ? 'Cancel' : 'Add Account'}
              </button>
              <button type="button" className={compactButtonCls} onClick={() => { setError(null); secrets.forget(); void context.reload(); }}>
                Refresh
              </button>
            </div>
          ) : null}
        </div>

        {tab === 'communication' ? (
          <Tabs.Content value={tab} className="grid min-h-0 flex-1 items-start gap-4 overflow-y-auto pr-1 xl:grid-cols-2">
            <TelegramBotSection />
            <PhonePushSetupSection />
          </Tabs.Content>
        ) : (
          <Tabs.Content value={tab} className="flex min-h-0 flex-1 flex-col gap-3">
            {adding ? <NewAccountForm key={tab} tab={tab} onClose={() => setAdding(false)} /> : null}
            {shownError ? <div className="rounded-lg border border-red/40 bg-red/10 px-3 py-2 text-sm text-red">{shownError}</div> : null}
            <div className="min-h-0 flex-1 overflow-y-auto pr-1 xl:overflow-hidden">
              {loading ? (
                <div className={messageCls}>Loading trading accounts…</div>
              ) : accounts.length === 0 ? (
                <div className={messageCls}>No accounts yet.</div>
              ) : !selected ? (
                <div className={messageCls}>{tab === 'payment' ? 'No payment accounts yet.' : 'No trading accounts yet.'}</div>
              ) : (
                <div className="grid min-h-full content-start gap-3 xl:h-full xl:grid-cols-[minmax(19rem,24rem)_minmax(0,1fr)] xl:gap-4">
                  <div className="grid content-start gap-3 xl:min-h-0 xl:overflow-y-auto xl:pr-1">
                    <AccountsList
                      groups={activeGroups}
                      selectedID={selected.id}
                      onSelect={id => {
                        setSelectedID(id);
                        setDrawerOpen(true);
                      }}
                      onReorder={tab === 'payment' ? (from, to) => void reorder(from, to) : undefined}
                    />
                  </div>
                  {isWide ? (
                    <div className="min-h-0 overflow-y-auto pl-1"><AccountDetail account={selected} /></div>
                  ) : (
                    <Dialog.Root open={drawerOpen} onOpenChange={setDrawerOpen}>
                      <Dialog.Portal>
                        <Dialog.Overlay className="fixed inset-0 z-50 bg-black/60" />
                        <Dialog.Content aria-describedby={undefined} className="fixed inset-y-0 right-0 z-50 flex w-full max-w-md flex-col border-l border-border bg-bg shadow-2xl">
                          <div className="flex items-center justify-between gap-2 border-b border-border px-3 py-2">
                            <Dialog.Close className={compactButtonCls}>← Back to list</Dialog.Close>
                            <Dialog.Title className="truncate text-xs font-semibold text-text">{summarizeAccount(selected, catalog).name}</Dialog.Title>
                          </div>
                          <div className="min-h-0 flex-1 overflow-y-auto p-3"><AccountDetail account={selected} /></div>
                        </Dialog.Content>
                      </Dialog.Portal>
                    </Dialog.Root>
                  )}
                </div>
              )}
            </div>
          </Tabs.Content>
        )}
      </Tabs.Root>
    </AccountsPanelContext>
  );
}

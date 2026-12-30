import type { CexBalancesResponse, CexDepositAddress, TradingAccount, TradingAccountCredentialReveal } from '../../types';
import { isLndWalletProvider } from '../../features/trading/providerRegistry';
import { updateAccount } from '../../utils/api';
import { InfoRow, InfoRowList, SecretField, StatTile } from './AccountDetailPrimitives';
import { useAccountsPanel, useSave } from './accountsPanel';
import { formatDate, formatTokenAmount, isCexAccount } from './accountFormat';
import { serviceOf, type AccountSummary } from './accountSummary';
import { useAccountExchange, type CexData } from './cexData';
import { AggregatedPermissionsRow } from './CexPermissions';
import { HedgeInstrumentSelector } from './CexSections';

const MAINNET_HINTS = ['bitcoin', 'btc', 'mainnet', 'onchain', 'on-chain'];

function pickMainnetDepositAddress(addresses: CexDepositAddress[]) {
  const btc = addresses.filter(entry => entry.asset.trim().toUpperCase() === 'BTC');
  for (const hint of MAINNET_HINTS) {
    const match = btc.find(entry =>
      entry.network.trim().toLowerCase().includes(hint) || entry.method?.trim().toLowerCase().includes(hint));
    if (match) return match;
  }
  return btc[0] ?? addresses[0];
}

function formatCexBalanceSummary({ bitcoin, fiat }: CexBalancesResponse) {
  return [
    ...(bitcoin ? [`BTC ${formatTokenAmount(bitcoin.available)}`] : []),
    ...fiat.map(entry => `${entry.asset} ${formatTokenAmount(entry.available, 2)}`),
  ].join(' · ');
}

const CREDENTIALS: [keyof TradingAccountCredentialReveal & keyof TradingAccount, string][] = [
  ['email', 'Email'],
  ['password', 'Password'],
  ['phone', 'Phone'],
  ['payment_tag', 'Payment Tag'],
];

export function AccountOverview({ account, summary, depositAddresses, balances }: {
  account: TradingAccount;
  summary: AccountSummary;
  depositAddresses: CexData<CexDepositAddress[]>;
  balances: CexData<CexBalancesResponse>;
}) {
  const { serviceVersions, secrets } = useAccountsPanel();
  const isCex = isCexAccount(account);
  const service = serviceOf(account, serviceVersions);
  const credentials = isCex || isLndWalletProvider(account.provider) ? [] : CREDENTIALS.filter(([field]) => account[field]);
  return (
    <div className="grid gap-3">
      {summary.isPayment || summary.linked || summary.badges.length > 0 ? (
        <div className="flex flex-wrap gap-1.5">
          {summary.linked ? (
            <span className="rounded-full border border-green/40 bg-green/10 px-2 py-0.5 text-[0.68rem] font-medium text-green">
              Linked
            </span>
          ) : summary.isPayment ? (
            <span className="rounded-full border border-red/40 bg-red/10 px-2 py-0.5 text-[0.68rem] font-medium text-red">
              Unlinked
            </span>
          ) : null}
          {summary.badges.map(badge => (
            <span key={badge} className="rounded-full border border-border px-2 py-0.5 text-[0.68rem] text-muted">
              {badge}
            </span>
          ))}
        </div>
      ) : null}
      {isCex ? <AggregatedPermissionsRow apiKeys={account.api_keys} /> : null}
      {summary.isPayment ? <NotificationChannels account={account} /> : null}
      <div className="grid grid-cols-2 gap-2 lg:grid-cols-3">
        {!summary.isPayment ? <StatTile label="Last check" value={formatDate(account.last_health_check)} /> : null}
        {service ? <StatTile label={service.label} value={service.version || 'Unavailable'} tone={service.version ? 'good' : 'bad'} /> : null}
        {isCex ? <CexTiles account={account} depositAddresses={depositAddresses} balances={balances} /> : null}
      </div>
      {credentials.length > 0 ? (
        <InfoRowList>
          {credentials.map(([field, label]) => (
            <InfoRow key={field} label={label}>
              <SecretField
                value={secrets.credentials[account.id]?.[field]}
                visible={secrets.isVisible(account.id, field)}
                revealing={secrets.isRevealing(account.id)}
                onToggle={() => secrets.toggleCredential(account.id, field)}
                copyable
              />
            </InfoRow>
          ))}
        </InfoRowList>
      ) : null}
      {isCex ? <CexRows account={account} depositAddresses={depositAddresses} /> : null}
    </div>
  );
}

function NotificationChannels({ account }: { account: TradingAccount }) {
  const { save, busy } = useSave(account.id);
  const channels = account.notification_channels ?? [];
  const setChannel = (channel: 'push' | 'email', enabled: boolean) => save(() => updateAccount(account.id, {
    provider: account.provider,
    category: account.category,
    email: account.email ?? '',
    password: account.password ?? '',
    phone: account.phone ?? '',
    payment_tag: account.payment_tag ?? '',
    notification_channels: (['push', 'email'] as const).filter(candidate => candidate === channel ? enabled : channels.includes(candidate)),
  }));
  return (
    <fieldset className="grid gap-1.5" disabled={busy}>
      <legend className="text-[0.6rem] font-medium uppercase tracking-wider text-muted">
        Incoming payment notification channels
      </legend>
      <div className="flex flex-wrap gap-1.5">
        {([['push', 'Push endpoint'], ['email', 'Email']] as const).map(([channel, label]) => {
          const checked = channels.includes(channel);
          return (
            <label
              key={channel}
              className={`inline-flex cursor-pointer items-center gap-1.5 rounded-full border px-2.5 py-1 text-[0.68rem] font-medium transition ${
                checked
                  ? 'border-green/40 bg-green/10 text-green'
                  : 'border-border bg-bg text-muted hover:border-accent/40 hover:text-text'
              }`}
            >
              <input type="checkbox" className="sr-only" checked={checked} onChange={event => setChannel(channel, event.target.checked)} />
              {checked ? '✓ ' : ''}{label}
            </label>
          );
        })}
        {busy ? <span className="self-center text-[0.65rem] text-muted">Saving…</span> : null}
      </div>
      <span className="text-[0.65rem] text-muted">
        Confirm each channel that can report an incoming payment for this account.
      </span>
    </fieldset>
  );
}

function CexTiles({ account, depositAddresses, balances }: { account: TradingAccount; depositAddresses: CexData<CexDepositAddress[]>; balances: CexData<CexBalancesResponse> }) {
  const { permissions, exchange } = useAccountExchange(account);
  const fee = exchange?.fee_snapshot?.spot_taker_fee_percent;
  const instrument = exchange?.active_hedge_instrument;
  const overridden = exchange?.policy.hedge_instrument && exchange.policy.hedge_instrument !== exchange.default_hedge_instrument;
  const hasDepositAddress = Boolean(depositAddresses.data?.length);
  return (
    <>
      <StatTile
        label="Balances"
        value={balances.data && formatCexBalanceSummary(balances.data) || (balances.loading ? 'Loading…' : balances.error ?? 'No balances returned.')}
      />
      <StatTile label="Spot taker fee" value={fee != null ? `${fee * 100}%` : permissions?.loading ? 'Loading…' : '—'} />
      <StatTile
        label="Deposit address"
        value={hasDepositAddress ? 'Ready' : depositAddresses.loading ? 'Loading…' : 'Not set'}
        tone={hasDepositAddress ? 'good' : depositAddresses.loading ? 'default' : 'bad'}
      />
      {instrument ? <StatTile label="Hedge instrument" value={overridden ? instrument : `${instrument} (default)`} /> : null}
    </>
  );
}

function CexRows({ account, depositAddresses }: { account: TradingAccount; depositAddresses: CexData<CexDepositAddress[]> }) {
  const { secrets } = useAccountsPanel();
  const { exchange } = useAccountExchange(account);
  const deposit = pickMainnetDepositAddress(depositAddresses.data ?? []);
  const field = `cex-deposit:${deposit?.address}`;
  return (
    <InfoRowList>
      <InfoRow label="BTC deposit address (mainnet)">
        {deposit ? (
          <SecretField
            value={deposit.address}
            visible={secrets.isVisible(account.id, field)}
            onToggle={() => secrets.toggle(account.id, field)}
            copyable
          />
        ) : depositAddresses.loading ? (
          <span className="text-muted">Loading…</span>
        ) : depositAddresses.error ? (
          <span className="text-red">{depositAddresses.error}</span>
        ) : (
          <span className="text-muted">No BTC deposit address on this account yet.</span>
        )}
      </InfoRow>
      {exchange?.supported_hedge_instruments?.length ? (
        <InfoRow label="Futures hedge instrument">
          <HedgeInstrumentSelector account={account} />
        </InfoRow>
      ) : null}
    </InfoRowList>
  );
}

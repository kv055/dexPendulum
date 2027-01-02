import { useQuery } from '@tanstack/react-query';
import { errorMessage } from '../../api/client';
import { useAction } from '../../shared/queryClient';
import type { CexHedgePosition, TradingAccount } from '../../types';
import { fetchCexHedgePositions, fetchCexSpotTrades, fetchCexWithdrawalAddresses } from '../../utils/api';
import { CollapsibleSection, SecretField, SectionState } from './AccountDetailPrimitives';
import { onDemand, PANEL_DATA_KEY, useAccountsPanel, useViewState } from './accountsPanel';
import { compactButtonCls, formatDate, formatRelativeTime, formatTokenAmount } from './accountFormat';
import { ResourceCard } from './accountUi';
import { cexData, useAccountExchange } from './cexData';

/** Exchange data behind a section. It loads each time the section opens or on request, not on every render of the tab. */
function useCexData<T>(accountId: number, name: string, load: (accountId: number) => Promise<T>, open: boolean) {
  return cexData(useQuery({
    ...onDemand,
    queryKey: [PANEL_DATA_KEY, 'cex', accountId, name],
    queryFn: () => load(accountId),
    enabled: open,
  }));
}

function HedgePositionCard({ position, label }: { position: CexHedgePosition; label: string }) {
  return (
    <ResourceCard title={`${label} #${position.transaction_id}`}>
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

export function HedgeInstrumentSelector({ account }: { account: TradingAccount }) {
  const { permissions, exchange } = useAccountExchange(account);
  const update = useAction();
  const options = exchange?.supported_hedge_instruments ?? [];
  if (!exchange || options.length === 0) return null;

  const defaultSymbol = exchange.default_hedge_instrument || options.find(opt => opt.is_default)?.symbol || options[0].symbol;
  const activeSymbol = exchange.active_hedge_instrument || exchange.policy.hedge_instrument || defaultSymbol;
  const isOverridden = Boolean(exchange.policy.hedge_instrument) && exchange.policy.hedge_instrument !== defaultSymbol;
  const saving = permissions?.updating === exchange.exchange;

  const select = (nextSymbol: string) => update.run(async () => {
    await permissions?.updatePolicy(exchange.exchange, {
      spot_enabled: exchange.policy.spot_enabled,
      hedge_enabled: exchange.policy.hedge_enabled,
      hedge_instrument: nextSymbol === defaultSymbol ? '' : nextSymbol,
    });
  });

  return (
    <div className="flex flex-col gap-1" data-testid={`hedge-instrument-control-${exchange.exchange}`}>
      <div className="flex flex-wrap items-center gap-2">
        <select
          aria-label={`${account.provider} futures hedge instrument`}
          className="rounded-md border border-border bg-bg px-2 py-1 text-xs text-text outline-none focus:border-accent disabled:cursor-not-allowed disabled:opacity-60"
          value={activeSymbol}
          disabled={saving || options.length <= 1}
          onChange={event => select(event.target.value)}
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
            onClick={() => select(defaultSymbol)}
          >
            Reset to default ({defaultSymbol})
          </button>
        ) : (
          <span className="text-[0.65rem] text-muted">Using default</span>
        )}
        {saving ? <span className="text-[0.65rem] text-muted">Saving…</span> : null}
      </div>
      {update.error ? <span className="text-[0.65rem] text-red">{errorMessage(update.error, 'Failed to update hedge instrument.')}</span> : null}
    </div>
  );
}

export function CexHedgingSection({ account }: { account: TradingAccount }) {
  const [open, setOpen] = useViewState(`${account.id}:cexHedging`, false);
  const slice = useCexData(account.id, 'hedge-positions', fetchCexHedgePositions, open);
  const positions = slice.data;
  const activeCount = positions?.active.length ?? 0;
  const pastCount = positions?.past.length ?? 0;
  const { exchange } = useAccountExchange(account);
  return (
    <CollapsibleSection
      title="Hedging"
      count={activeCount + pastCount || undefined}
      warn={!!slice.error}
      open={open}
      onToggle={() => { setOpen(!open); if (!open) slice.reload(); }}
      actions={
        <button type="button" className={compactButtonCls} disabled={slice.loading} onClick={slice.reload}>
          {slice.loading ? 'Refreshing…' : 'Refresh'}
        </button>
      }
    >
      {exchange?.supported_hedge_instruments?.length ? (
        <div className="rounded border border-border/70 bg-bg/40 px-2.5 py-2 mb-1 grid gap-1">
          <span className="text-[0.6rem] font-medium uppercase tracking-wider text-muted">
            Futures hedge instrument
          </span>
          <HedgeInstrumentSelector account={account} />
        </div>
      ) : null}
      <p className="text-[0.65rem] text-muted leading-relaxed px-1">
        Hedge positions linked to MM transactions for this exchange.
      </p>
      <SectionState loading={slice.loading} error={slice.error} emptyMessage="No hedge positions recorded yet." hasData={!!positions && (positions.active.length > 0 || positions.past.length > 0)} onRetry={slice.reload} />
      {positions ? (
        <div className="grid gap-2">
          <div className="text-xs font-semibold text-text px-1">Active ({positions.active.length})</div>
          {positions.active.length > 0 ? (
            <div className="grid gap-1.5 sm:grid-cols-2">
              {positions.active.map(position => <HedgePositionCard key={position.transaction_id} position={position} label="Active" />)}
            </div>
          ) : (
            <div className="text-[0.65rem] text-muted px-1">No active hedge positions.</div>
          )}
          <div className="text-xs font-semibold text-text px-1 pt-1">Past ({positions.past.length})</div>
          {positions.past.length > 0 ? (
            <div className="grid gap-1.5 sm:grid-cols-2">
              {positions.past.map(position => <HedgePositionCard key={position.transaction_id} position={position} label="Past" />)}
            </div>
          ) : (
            <div className="text-[0.65rem] text-muted px-1">No past hedge positions.</div>
          )}
        </div>
      ) : null}
    </CollapsibleSection>
  );
}

export function CexSpotTradesSection({ account }: { account: TradingAccount }) {
  const [open, setOpen] = useViewState(`${account.id}:cexSpotTrades`, false);
  const slice = useCexData(account.id, 'spot-trades', fetchCexSpotTrades, open);
  const trades = slice.data ?? [];
  return (
    <CollapsibleSection
      title="Spot Market Transactions"
      count={trades.length || undefined}
      warn={!!slice.error}
      open={open}
      onToggle={() => { setOpen(!open); if (!open) slice.reload(); }}
      actions={
        <button type="button" className={compactButtonCls} disabled={slice.loading} onClick={slice.reload}>
          {slice.loading ? 'Refreshing…' : 'Refresh'}
        </button>
      }
    >
      <SectionState loading={slice.loading} error={slice.error} emptyMessage="No spot trades returned yet." hasData={trades.length > 0} onRetry={slice.reload} />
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
}

export function CexWithdrawalAddressesSection({ account }: { account: TradingAccount }) {
  const { secrets } = useAccountsPanel();
  const [open, setOpen] = useViewState(`${account.id}:cexWithdrawalAddresses`, false);
  const slice = useCexData(account.id, 'withdrawal-addresses', fetchCexWithdrawalAddresses, open);
  const addresses = slice.data ?? [];
  return (
    <CollapsibleSection
      title="Withdrawal addresses"
      count={addresses.length || undefined}
      warn={!!slice.error}
      open={open}
      onToggle={() => { setOpen(!open); if (!open) slice.reload(); }}
      actions={
        <button type="button" className={compactButtonCls} disabled={slice.loading} onClick={slice.reload}>
          {slice.loading ? 'Refreshing…' : 'Refresh'}
        </button>
      }
    >
      <p className="text-[0.65rem] text-muted leading-relaxed px-1">
        Whitelisted BTC withdrawal addresses saved on the exchange, fetched with the account API keys.
      </p>
      <SectionState loading={slice.loading} error={slice.error} emptyMessage="No whitelisted withdrawal addresses returned." hasData={addresses.length > 0} onRetry={slice.reload} />
      {addresses.length > 0 ? (
        <div className="grid">
          {addresses.map((entry, idx) => {
            const addressField = `cex-withdrawal:${entry.address}:${idx}`;
            const addressVisible = secrets.isVisible(account.id, addressField);
            return <div
              key={`${entry.address}-${idx}`}
              className="flex flex-wrap items-center justify-between gap-x-1.5 gap-y-0.5 px-1 py-1.5 text-[0.65rem] leading-tight border-b border-border/40 last:border-0"
            >
              {entry.label?.trim() ? (
                <span className="max-w-[40%] truncate text-text" title={addressVisible ? entry.label : undefined}>{addressVisible ? entry.label : '••••••••'}</span>
              ) : null}
              <SecretField value={entry.address} visible={addressVisible} onToggle={() => secrets.toggle(account.id, addressField)} copyable />
              {entry.network ? <span className="text-muted/60">{entry.network}</span> : null}
              {entry.tag ? <span className="text-muted/60">tag:{addressVisible ? entry.tag : '••••••••'}</span> : null}
              {entry.whitelisted === false ? <span className="text-yellow">unverified</span> : null}
            </div>;
          })}
        </div>
      ) : null}
    </CollapsibleSection>
  );
}

export function CexFeesSection({ account }: { account: TradingAccount }) {
  const { permissions, exchange } = useAccountExchange(account);
  const [open, setOpen] = useViewState(`${account.id}:cexFees`, false);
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
		warn={Boolean(snapshot && (staleComponents.length > 0 || !(snapshot.ask_available ?? snapshot.spot_available) || !(snapshot.bid_available ?? snapshot.spot_available))) || Boolean(permissions?.error)}
      open={open}
      onToggle={() => setOpen(!open)}
      actions={
        <button type="button" className={compactButtonCls} disabled={permissions?.loading} onClick={() => permissions?.reload()}>
          {permissions?.loading ? 'Refreshing…' : 'Refresh'}
        </button>
      }
    >
      <SectionState
        loading={permissions?.loading ?? false}
        error={permissions?.error ?? null}
        emptyMessage="No persisted fee policy found."
        hasData={!!snapshot}
        onRetry={() => permissions?.reload()}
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
}

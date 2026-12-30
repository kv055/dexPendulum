import { useEffect, useState } from 'react';
import { apiFetch, errorMessage } from '../api/client';
import { confirmFiatReceived } from '../utils/api';
import { useTimezone } from '../hooks/useTimezone';
import { formatDateTimeParts } from '../utils/formatters';
import { RecordSettlement, RecoveryCheck, ResolveReview } from './TradeReconciliation';
import { LoadingSpinner } from './LoadingSpinner';

interface MmTransaction {
  id: number;
  direction: string;
  fiat_amount: number;
  fiat_currency: string;
  cex: string;
  dex: string;
  status: string;
  status_reason?: string | null;
  total_transaction_pnl: number | null;
  realized_at?: string;
  premium_over_cex_price_to_break_even_prediction: number;
  created_at: string;
  updated_at: string;
  transaction_complete?: boolean;
  payment_method?: string;
  [key: string]: unknown;
}

interface MmTransactionListResponse {
  transactions: MmTransaction[];
  total: number;
  limit: number;
  offset: number;
}

const STATUS_LABELS: Record<string, string> = {
  TransactionNeedsReview: 'Transaction review',
  CexTradeflowStarted: 'CEX trade started',
  HedgeFailedNeedsReview: 'Hedge review',
  CexTradeflowNeedsReview: 'CEX trade review',
  HedgelessTradeStarted: 'Hedgeless started',
  HedgelessPreparationFailed: 'Preparation failed',
  LiquidityPreparationNeedsReview: 'Liquidity review',
  HedgelessFundingInitiated: 'DEX funding started',
  HedgelessFundingNeedsReview: 'DEX funding review',
  DexTakenFundingNeedsReview: 'Taken funding review',
  CexTradeSuccessful: 'CEX trade',
  CexCryptoWithdrawalInitiated: 'Withdrawal started',
  CexCryptoWithdrawalArrived: 'Withdrawal arrived',
  DexPositionTaken: 'DEX taken',
  DexFiatHasArrived: 'Fiat arrived',
  DexPositionReleased: 'Released',
};

// Mirrors the financial evidence required by the settlement endpoint.
// A pre-submission cancellation has no statement to reconcile.
function hasFinancialActivity(tx: MmTransaction) {
  return tx.status === 'DexPositionReleased' || Number(tx.cex_bitcoin_amount) > 0 ||
    tx.dex_fiat_arrival != null || tx.cex_transaction_details != null ||
    tx.cex_counter_position_open_details != null || tx.cex_to_dex_withdrawal_tx_details != null ||
    tx.btc_pool_refill_details != null ||
    (typeof tx.dex_offer_taken === 'string' && Date.parse(tx.dex_offer_taken) > 0);
}

function statusTone(status: string) {
  if (status === 'DexPositionReleased') return 'text-green border-green/30 bg-green/8';
  if (status === 'DexPositionTaken' || status === 'DexFiatHasArrived') return 'text-blue border-blue/30 bg-blue/8';
  if (status.endsWith('NeedsReview') || status.endsWith('Failed')) return 'text-red border-red/30 bg-red/8';
  if (status === 'CexTradeSuccessful' || status === 'CexCryptoWithdrawalArrived') return 'text-accent border-accent/30 bg-[rgba(247,147,26,0.08)]';
  return 'text-muted border-border bg-bg/30';
}

/** Rows waiting for fiat: the operator may confirm arrival manually. */
function canConfirmFiat(entry: Pick<MmTransaction, 'status' | 'direction' | 'transaction_complete'>) {
  return entry.status === 'DexPositionTaken'
    && !entry.transaction_complete
    && (entry.direction || 'bid').toLowerCase() === 'bid';
}

/** Rows on which every worker has stopped. Mirrors db.ParkedForReview. */
function isParked(entry: MmTransaction) {
  if (entry.status === 'DexPositionReleased') {
    return entry.trade_mode === 'hedgeless_double_collateral' && entry.btc_pool_refill_status === 'needs_review';
  }
  return !entry.transaction_complete && entry.status.endsWith('NeedsReview');
}

/** The pool refill stopped before the BTC was bought. The DEX sale itself can still be running. */
function canRetryRefill(entry: MmTransaction) {
  const { attempts = [] } = (entry.btc_pool_refill_details ?? {}) as { attempts?: { withdrawal?: unknown; spot_bought_at?: string }[] };
  const last = attempts.at(-1);
  return !entry.transaction_complete && entry.btc_pool_refill_status === 'needs_review' &&
    ['DexPositionTaken', 'DexFiatHasArrived', 'DexPositionReleased'].includes(entry.status) && !last?.withdrawal && !last?.spot_bought_at;
}

function isClosedReview(entry: Pick<MmTransaction, 'status' | 'transaction_complete'>) {
  return !!entry.transaction_complete && entry.status.endsWith('NeedsReview');
}

function formatFiatAmount(entry: MmTransaction) {
  return Number.isFinite(entry.fiat_amount)
    ? `${entry.fiat_amount.toLocaleString('de-DE', { maximumFractionDigits: 2 })} ${entry.fiat_currency}`
    : `n/a ${entry.fiat_currency}`;
}

function formatSignedPct(value: number) {
  if (!Number.isFinite(value)) return 'n/a';
  const sign = value > 0 ? '+' : '';
  return `${sign}${value.toFixed(2)}%`;
}

function formatSignedCurrency(value: number, currency: string) {
  if (!Number.isFinite(value)) return 'n/a';
  const formatted = new Intl.NumberFormat('de-DE', {
    style: 'currency',
    currency: currency || 'EUR',
    maximumFractionDigits: 2,
  }).format(value);
  return value > 0 ? `+${formatted}` : formatted;
}

export function MmTransactionsLog() {
  const { timezone } = useTimezone();
  const [entries, setEntries] = useState<MmTransaction[]>([]);
  const [expanded, setExpanded] = useState<number | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [details, setDetails] = useState<Record<number, MmTransaction>>({});
  const [detailLoading, setDetailLoading] = useState<number | null>(null);
  const [confirming, setConfirming] = useState<MmTransaction | null>(null);
  const [confirmNote, setConfirmNote] = useState('');
  const [confirmBusy, setConfirmBusy] = useState(false);
  const [confirmResult, setConfirmResult] = useState<Record<number, { ok: boolean; message: string }>>({});

  function openConfirm(entry: MmTransaction) {
    setConfirming(details[entry.id] ?? entry);
    setConfirmNote('');
  }

  async function submitConfirm() {
    if (!confirming || confirmBusy) return;
    const target = confirming;
    setConfirmBusy(true);
    try {
      const result = await confirmFiatReceived(target.id, confirmNote.trim() || undefined);
      setConfirmResult(current => ({ ...current, [target.id]: { ok: result.release_enqueued, message: result.message } }));
      setEntries(current => current.map(e => e.id === target.id ? { ...e, status: 'DexFiatHasArrived' } : e));
      setConfirming(null);
    } catch (err) {
      setConfirmResult(current => ({ ...current, [target.id]: { ok: false, message: errorMessage(err, 'Could not confirm the fiat arrival.') } }));
      setConfirming(null);
    } finally {
      setConfirmBusy(false);
    }
  }

  async function toggleEntry(entry: MmTransaction) {
    if (expanded === entry.id) {
      setExpanded(null);
      return;
    }
    setExpanded(entry.id);
    if (details[entry.id]) return;

    setDetailLoading(entry.id);
    try {
      const detail = await apiFetch<MmTransaction>(`/api/taker-controller/transactions/${entry.id}`);
      if (detail?.id === entry.id && typeof detail.status === 'string') {
        setDetails(current => ({ ...current, [entry.id]: detail }));
      }
    } catch (err) {
      const message = err instanceof Error ? err.message : 'Failed to load transaction detail';
      setError(message);
    } finally {
      setDetailLoading(current => current === entry.id ? null : current);
    }
  }

  useEffect(() => {
    let active = true;

    const load = async () => {
      try {
        const data = await apiFetch<MmTransactionListResponse>('/api/taker-controller/transactions?limit=20');
        if (!active) return;
        setEntries(data.transactions);
        // A worker or another operator may have completed the trade while
        // this view was open. Discard details superseded by the new row.
        setDetails(current => Object.fromEntries(data.transactions.flatMap(row => {
          const cached = current[row.id];
          return cached && cached.updated_at >= row.updated_at ? [[row.id, cached]] : [];
        })));
        setError(null);
      } catch (err) {
        if (!active) return;
        const message = err instanceof Error ? err.message : 'Failed to load MM transactions';
        setError(message);
      } finally {
        if (active) setLoading(false);
      }
    };

    load();
    const id = setInterval(load, 30_000);
    return () => {
      active = false;
      clearInterval(id);
    };
  }, []);

  return (
    <div className="absolute inset-0 overflow-y-auto flex flex-col gap-0.5">
      {loading && <LoadingSpinner size={88} label="Loading MM logs" />}
      {!loading && error && (
        <span className="text-red text-[0.75rem] px-1">{error}</span>
      )}
      {!loading && !error && entries.length === 0 && (
        <span className="text-muted text-[0.75rem] px-1">No taker controller transactions yet.</span>
      )}

      {entries.map(entry => {
        const created = formatDateTimeParts(entry.created_at, timezone);
        const updated = formatDateTimeParts(entry.updated_at, timezone);
        const isOpen = expanded === entry.id;
        const closedReview = isClosedReview(entry);
        const statusLabel = closedReview ? 'Closed' : STATUS_LABELS[entry.status] ?? entry.status;
        const premium = formatSignedPct(entry.premium_over_cex_price_to_break_even_prediction ?? 0);
        const detail = details[entry.id] ?? entry;
        const needsSettlement = detail.transaction_complete && hasFinancialActivity(detail);
        const pnl = (detail.realized_at || !!detail.realized_settlement) && detail.total_transaction_pnl != null
          ? formatSignedCurrency(detail.total_transaction_pnl, 'EUR')
          : detail.transaction_complete && !needsSettlement ? 'No activity' : 'Unreconciled';

        return (
          <div key={entry.id} className="border-b border-border last:border-0">
            <button
              onClick={() => void toggleEntry(entry)}
              className="w-full flex items-center gap-2 text-[0.75rem] py-1.5 bg-transparent border-none cursor-pointer text-left hover:bg-white/5 rounded px-1 transition-colors"
            >
              <span className="text-muted shrink-0 w-26">{created.day} {created.time}</span>
              <span className="text-text shrink-0 w-12 font-medium">#{entry.id}</span>
              <span className="text-text shrink-0 hidden sm:inline w-22">{entry.cex} → {entry.dex}</span>
              <span className="text-text shrink-0 hidden 2xl:inline">
                {Number.isFinite(entry.fiat_amount) ? entry.fiat_amount.toLocaleString('de-DE', { maximumFractionDigits: 2 }) : 'n/a'} {entry.fiat_currency}
              </span>
              <span className={`shrink-0 rounded-full border px-2 py-0.5 text-[0.65rem] ${statusTone(closedReview ? '' : entry.status)}`}>
                {statusLabel}
              </span>
              <span className="ml-auto text-muted">{isOpen ? '▲' : '▼'}</span>
            </button>

            {canConfirmFiat(entry) && (
              <div className="flex items-center gap-2 px-1 pb-1.5">
                <button
                  type="button"
                  onClick={() => openConfirm(entry)}
                  className="rounded border border-accent/50 bg-transparent px-2 py-0.5 text-[0.68rem] text-accent cursor-pointer hover:bg-accent/10"
                >
                  Fiat received → release
                </button>
              </div>
            )}
            {confirmResult[entry.id] && (
              <div role="status" className={`px-1 pb-1.5 text-[0.68rem] ${confirmResult[entry.id].ok ? 'text-green' : 'text-red'}`}>
                {confirmResult[entry.id].message}
              </div>
            )}

            {isOpen && (
              <>
                {!detailLoading && (!detail.transaction_complete || detail.btc_pool_refill_status === 'needs_review') &&
                  <RecoveryCheck id={entry.id} />}
                {!detailLoading && (isParked(detail) || canRetryRefill(detail)) &&
                  <ResolveReview
                    id={entry.id}
                    dex={entry.dex}
                    cex={entry.cex}
                    canClose={isParked(detail)}
                    canRetryRefill={canRetryRefill(detail)}
                    canResume={detail.status === 'TransactionNeedsReview' && detail.dex_fiat_arrival != null}
                    onResolved={result => {
                      setConfirmResult(current => ({ ...current, [entry.id]: { ok: true, message: result.message } }));
                      const change = { status: result.status, transaction_complete: result.transaction_complete };
                      setEntries(current => current.map(e => e.id === entry.id ? { ...e, ...change } : e));
                      setDetails(current => ({ ...current, [entry.id]: { ...detail, ...change } }));
                      void apiFetch<MmTransaction>(`/api/taker-controller/transactions/${entry.id}`)
                        .then(row => setDetails(current => ({ ...current, [entry.id]: row })))
                        .catch(() => setError('Decision recorded. Reload to see the current trade.'));
                    }}
                  />}
                {!detailLoading && needsSettlement && !detail.realized_at && !detail.realized_settlement &&
                  (detail.trade_mode !== 'hedgeless_double_collateral' || detail.btc_pool_refill_status === 'restored') &&
                  <RecordSettlement id={entry.id} onSaved={receipt => {
                    setDetails(current => ({ ...current, [entry.id]: {
                      ...detail, total_transaction_pnl: receipt.net_eur_cents / 100, realized_settlement: receipt,
                    } }));
                    void apiFetch<MmTransaction>(`/api/taker-controller/transactions/${entry.id}`)
                      .then(row => setDetails(current => ({ ...current, [entry.id]: row })))
                      .catch(() => setError('Settlement recorded. Reload to see the timestamp.'));
                  }} />}
                <TransactionDetail
                  entry={detail}
                  loading={detailLoading === entry.id}
                  premium={premium}
                  pnl={pnl}
                  updated={`${updated.day} ${updated.time}`}
                />
              </>
            )}
          </div>
        );
      })}

      {confirming && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4" role="dialog" aria-modal="true" aria-labelledby="confirm-fiat-title">
          <div className="w-full max-w-md rounded-lg border border-border bg-surface p-4 text-[0.78rem] flex flex-col gap-3">
            <h4 id="confirm-fiat-title" className="text-[0.85rem] font-semibold text-text">Confirm fiat received for #{confirming.id}?</h4>
            <p className="text-muted">
              Only confirm after you have checked your payment account yourself. This marks the fiat as arrived
              and releases the BTC on the DEX; a release cannot be undone.
            </p>
            <dl className="grid grid-cols-[8rem_minmax(0,1fr)] gap-x-3 gap-y-1">
              <dt className="text-muted">Amount</dt><dd className="text-text font-medium">{formatFiatAmount(confirming)}</dd>
              <dt className="text-muted">Currency</dt><dd className="text-text">{confirming.fiat_currency || 'n/a'}</dd>
              <dt className="text-muted">Payment account</dt><dd className="text-text">{confirming.payment_method || 'n/a'}</dd>
              <dt className="text-muted">DEX</dt><dd className="text-text">{confirming.dex || 'n/a'}</dd>
            </dl>
            <label className="flex flex-col gap-1">
              <span className="text-muted">Note (optional)</span>
              <input
                type="text"
                maxLength={500}
                value={confirmNote}
                onChange={event => setConfirmNote(event.target.value)}
                className="rounded border border-border bg-bg px-2 py-1 text-text"
              />
            </label>
            <div className="flex justify-end gap-2">
              <button type="button" className="lt-button" onClick={() => setConfirming(null)} disabled={confirmBusy}>Cancel</button>
              <button type="button" className="lt-button lt-button--primary" onClick={() => void submitConfirm()} disabled={confirmBusy}>
                {confirmBusy ? 'Confirming…' : 'Fiat received → release'}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

const SUMMARY_KEYS = new Set([
  'id', 'direction', 'fiat_amount', 'fiat_currency', 'cex', 'dex', 'status',
  'status_reason', 'premium_over_cex_price_to_break_even_prediction',
  'total_transaction_pnl', 'updated_at',
]);

function fieldLabel(key: string) {
  return key.replaceAll('_', ' ').replace(/\b\w/g, letter => letter.toUpperCase());
}

function fieldValue(value: unknown) {
  if (value === null || value === undefined || value === '') return '—';
  if (typeof value === 'boolean') return value ? 'Yes' : 'No';
  if (typeof value === 'object') return JSON.stringify(value, null, 2);
  return String(value);
}

function TransactionDetail({ entry, loading, premium, pnl, updated }: {
  entry: MmTransaction;
  loading: boolean;
  premium: string;
  pnl: string;
  updated: string;
}) {
  const remainingFields = Object.entries(entry).filter(([key]) => !SUMMARY_KEYS.has(key));
  return (
    <div className="px-2 pb-2 pt-0.5 text-[0.7rem]">
      <div className="grid grid-cols-[minmax(8rem,0.8fr)_minmax(0,1.2fr)] gap-x-3 gap-y-1">
        <span className="text-muted">Route</span><span className="text-text">{entry.direction || 'n/a'} · {entry.cex} → {entry.dex}</span>
        <span className="text-muted">Fiat amount</span><span className="text-text">{Number.isFinite(entry.fiat_amount) ? entry.fiat_amount.toLocaleString('de-DE', { maximumFractionDigits: 2 }) : 'n/a'} {entry.fiat_currency}</span>
        <span className="text-muted">Break-even premium</span><span className={premium.startsWith('+') ? 'text-green' : 'text-text'}>{premium}</span>
        <span className="text-muted">Recorded PnL</span><span className={(entry.total_transaction_pnl ?? 0) > 0 ? 'text-green' : (entry.total_transaction_pnl ?? 0) < 0 ? 'text-red' : 'text-text'}>{pnl}</span>
        <span className="text-muted">Updated</span><span className="text-text">{updated}</span>
        {entry.status_reason && <><span className="text-muted">Status reason</span><span className="text-red break-words">{entry.status_reason}</span></>}
        {loading && <span className="col-span-2 text-muted py-1">Loading full transaction…</span>}
        {!loading && remainingFields.map(([key, value]) => (
          <div key={key} className="contents">
            <span className="text-muted break-words">{fieldLabel(key)}</span>
            <span className="text-text whitespace-pre-wrap break-all font-mono text-[0.65rem]">{fieldValue(value)}</span>
          </div>
        ))}
      </div>
    </div>
  );
}

import { useEffect, useMemo, useRef, useState } from 'react';
import type { Offer, CexSpotBuyResult, CexHedgeOpenResult, CexTradeflowResult, HedgePositionUpdate, PreTradeCheckReport, PreTradeCheckResult, TradeMode, WithdrawalTrackResult } from '../types';
import { ExchangeTag } from './ExchangeTag';
import { ErrorText } from './ErrorText';
import { toShownError, type ShownError } from '../utils/shownError';
import { stripTrailingZeros } from '../utils/numberFormat';
import { premiumClass } from '../utils/formatters';
import { acceptBisqExecution, cexTradeflow, cexPreTradeCheck, fetchMMTransaction, createExecutionQuote, quoteBisqExecution, type BisqAcceptance, type ExecutionQuote } from '../api/execution';
import { useFilters } from '../hooks/useFilters';
import { useHedgeStream } from '../hooks/useHedgeStream';
import { useWithdrawalTrack } from '../hooks/useWithdrawalTrack';
import { isPublicEdition, PUBLIC_TRADING_UNAVAILABLE } from '../edition';
import { CapitalRequiredSection, AbortCostSection, SizeToggle } from './OfferBreakdownPanel';
import type { SizeMode } from './OfferBreakdownPanel';
import {
  getBtcMax,
  getBtcMin,
  getCappedTradeSizeBtc,
  getDisplayCostBreakdown,
  getRefPrice,
  getMinTradeSizeBtc,
  hasCappedScenario,
  hasMinScenario,
} from '../utils/offerAccess';
import {
  DEFAULT_MANUAL_ROUTE_SELECTION,
  resolveTradeBreakdown,
  type ManualRouteSelection,
} from '../utils/manualRoute';

type Unit = 'btc' | 'fiat';
type Tab = 'preview' | 'spot' | 'hedge' | 'wallet';

interface SubmitState {
  phase: 'idle' | 'submitting' | 'done' | 'error';
  result?: CexSpotBuyResult;
  error?: ShownError;
  /** Shown when this leg completed but a later leg failed (no result is returned then). */
  note?: string;
}

interface HedgeState {
  phase: 'idle' | 'submitting' | 'done' | 'error';
  result?: CexHedgeOpenResult;
  funding?: CexTradeflowResult['dex_funding'];
  error?: ShownError;
  note?: string;
}

interface WalletState {
  phase: 'idle' | 'submitting' | 'done' | 'error';
  result?: CexTradeflowResult['withdrawal'];
  transactionId?: number;
  poolRefill?: CexTradeflowResult['pool_refill'];
  accepted?: boolean;
  txStatus?: string;
  error?: ShownError;
}

interface ChecksState {
  phase: 'idle' | 'running' | 'done' | 'error';
  report?: PreTradeCheckReport;
  error?: ShownError;
}

type BisqQuoteState = {
  phase: 'idle' | 'loading' | 'done' | 'error';
  quote?: Awaited<ReturnType<typeof quoteBisqExecution>>;
  inputIdentity?: string;
  error?: ShownError;
};

// The legs of a CEX trade, in execution order, and the tab that shows each.
const TRADE_LEGS = ['spot', 'hedge', 'withdrawal'] as const;
type TradeLeg = typeof TRADE_LEGS[number];
const LEG_TAB: Record<TradeLeg, Tab> = { spot: 'spot', hedge: 'hedge', withdrawal: 'wallet' };
const LEG_LABEL: Record<TradeLeg, string> = { spot: 'spot buy', hedge: 'hedge', withdrawal: 'withdrawal' };

// Bisq answers these codes (older backends: these messages) only when the
// saved acceptance was never accepted, so it is safe to discard.
const BISQ_NEVER_ACCEPTED_CODES = new Set(['quote_expired', 'bisq_execution_expired']);
const BISQ_NEVER_ACCEPTED_MESSAGES = new Set(['bisq quote has expired', 'Bisq execution expired']);

/**
 * A trade submission that got no definite answer (unreachable server, gateway
 * timeout, or a gateway error the backend did not explain) may still have
 * started on the server, so the operator must check before retrying.
 */
function withUnknownOutcomeWarning(error: ShownError): ShownError {
  const unknown = error.status === 0 || ((error.status === 502 || error.status === 504) && !error.code) || error.code === 'timeout';
  if (!unknown) return error;
  return { ...error, message: `${error.message} The trade may still have started; check the Transactions panel before submitting it again.` };
}

// readSavedBisq reads the Bisq acceptance request saved under storageKey (the
// reload recovery for a submitted trade), or null when there is none.
function readSavedBisq(storageKey: string): { storageKey: string; request: BisqAcceptance | null } {
  try {
    const stored = JSON.parse(window.localStorage.getItem(storageKey) ?? 'null');
    const valid = typeof stored?.quote_id === 'string' && typeof stored?.idempotency_key === 'string';
    return { storageKey, request: valid ? stored : null };
  } catch {
    return { storageKey, request: null };
  }
}

function fmtBtc(n: number): string {
  return stripTrailingZeros(n.toFixed(8));
}

function fmtFiat(n: number, currency: string): string {
  try {
    return n.toLocaleString('de-DE', { style: 'currency', currency, maximumFractionDigits: 2 });
  } catch {
    return `${n.toLocaleString('de-DE', { maximumFractionDigits: 2 })} ${currency}`;
  }
}

function clamp(value: number, min: number | null, max: number | null): number {
  let v = value;
  if (min != null && v < min) v = min;
  if (max != null && v > max) v = max;
  return v;
}

function cexStatusLabel(status: string | undefined): string {
  if (!status) return '—';
  return status.replace(/_/g, ' ');
}

/** Logical display groups for pre-trade checks — order matches backend Run(). */
const PRE_TRADE_CHECK_GROUPS: { id: string; title: string; names: string[] }[] = [
  { id: 'capital', title: 'Capital', names: ['capital', 'liquidity_pool', 'lightning_liquidity', 'lsp_channel'] },
  { id: 'exchange', title: 'Exchange', names: ['permissions', 'lnd_wallet', 'whitelist'] },
  { id: 'payment', title: 'Payment', names: ['payment_setup', 'message_template'] },
  { id: 'ops', title: 'Operations', names: ['communication_gateway', 'fiat_controller_service', 'fiat_controller'] },
];

function groupPreTradeChecks(checks: PreTradeCheckResult[], isHedgeless: boolean, isLightningRoute: boolean) {
  const byName = new Map(checks.map(c => [c.name, c]));

  // Hedgeless must surface the BTC pool check for every DEX (including Swap).
  // Swap routes additionally require lightning_liquidity (channel capacity).
  if (isHedgeless && !byName.has('liquidity_pool')) {
    byName.set('liquidity_pool', {
      name: 'liquidity_pool',
      label: 'BTC liquidity pool',
      passed: false,
      message: 'BTC liquidity pool check was not returned by the server; rebuild taker-controller.',
    });
  }
  if (isLightningRoute && !byName.has('lightning_liquidity') && !byName.has('lsp_channel')) {
    byName.set('lightning_liquidity', {
      name: 'lightning_liquidity',
      label: 'LND Lightning liquidity',
      passed: false,
      message: 'Lightning liquidity check was not returned by the server; rebuild taker-controller.',
    });
  }
  if (isHedgeless && byName.has('capital') && byName.get('capital')!.label === 'Sufficient capital') {
    byName.set('capital', { ...byName.get('capital')!, label: 'Exchange fiat' });
  }

  const grouped = PRE_TRADE_CHECK_GROUPS
    .map(g => ({
      ...g,
      checks: g.names
        .filter(n => {
          if (n === 'liquidity_pool' && !isHedgeless && !byName.has(n)) return false;
          if (n === 'lightning_liquidity' && !isLightningRoute && !byName.has(n)) return false;
          return true;
        })
        .map(n => byName.get(n))
        .filter((c): c is PreTradeCheckResult => !!c),
    }))
    .filter(g => g.checks.length > 0);
  const known = new Set(PRE_TRADE_CHECK_GROUPS.flatMap(g => g.names));
  const leftover = checks.filter(c => !known.has(c.name));
  if (leftover.length > 0) {
    grouped.push({ id: 'other', title: 'Other', names: leftover.map(c => c.name), checks: leftover });
  }
  return grouped;
}

/** A skipped check did not pass but does not block the trade (operator setting). */
function isSkippedCheck(c: PreTradeCheckResult) {
  return !c.passed && c.status === 'skipped';
}

function checkTone(c: PreTradeCheckResult) {
  if (c.passed) return { text: 'text-green', badge: 'bg-green/15 text-green', icon: '✓', label: 'Pass' };
  if (isSkippedCheck(c)) return { text: 'text-amber-500', badge: 'bg-amber-500/15 text-amber-500', icon: '!', label: 'Skipped' };
  return { text: 'text-red', badge: 'bg-red/15 text-red', icon: '✗', label: 'Fail' };
}

function PreTradeChecksPanel({
  phase,
  report,
  error,
  isHedgeless = false,
  isLightningRoute = false,
}: {
  phase: ChecksState['phase'];
  report?: PreTradeCheckReport;
  error?: ShownError;
  isHedgeless?: boolean;
  isLightningRoute?: boolean;
}) {
  const groups = report ? groupPreTradeChecks(report.checks, isHedgeless, isLightningRoute) : [];
  const flatChecks = groups.flatMap(g => g.checks);
  const passedCount = flatChecks.filter(c => c.passed).length;
  const skippedCount = flatChecks.filter(isSkippedCheck).length;
  const totalCount = flatChecks.length;
  const allPassed = totalCount > 0 && passedCount + skippedCount === totalCount && !!report?.ok
    && !(isHedgeless && !report.checks.some(c => c.name === 'liquidity_pool'))
    && !(isLightningRoute && !report.checks.some(c => c.name === 'lightning_liquidity' || c.name === 'lsp_channel'));

  return (
    <div className="rounded-lg border border-border bg-bg overflow-hidden min-h-0 flex flex-col">
      <div className="flex items-center justify-between gap-2 px-3 py-2 border-b border-border/80 bg-surface/40 shrink-0">
        <span className="text-[0.62rem] uppercase tracking-widest font-semibold text-muted">Pre-trade checks</span>
        {phase === 'running' && (
          <span className="text-[0.62rem] text-accent animate-pulse">Running…</span>
        )}
        {phase === 'done' && report && (
          <span className={`text-[0.62rem] font-medium mono-nums ${!allPassed ? 'text-red' : skippedCount > 0 ? 'text-amber-500' : 'text-green'}`}>
            {passedCount}/{totalCount} passed{skippedCount > 0 && <span className="text-amber-500">, {skippedCount} skipped</span>}
          </span>
        )}
      </div>

      <div className="p-2.5 min-h-0 overflow-y-auto">
        {phase === 'running' && (
          <div className="flex items-center gap-2 text-[0.72rem] text-muted py-1">
            <span className="inline-block size-1.5 rounded-full bg-accent animate-pulse" />
            Verifying capital, exchange, payment, and operations…
          </div>
        )}
        {phase === 'error' && error && (
          <ErrorText error={error} className="text-[0.72rem]" />
        )}
        {phase === 'done' && (
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5">
            {groups.map(group => {
              const groupOk = group.checks.every(c => c.passed || isSkippedCheck(c));
              const groupWarn = group.checks.some(isSkippedCheck);
              return (
                <div key={group.id} className="flex flex-col gap-1 min-w-0">
                  <div className="flex items-center gap-1.5 px-0.5">
                    <span className={`size-1.5 rounded-full shrink-0 ${!groupOk ? 'bg-red/70' : groupWarn ? 'bg-amber-500/70' : 'bg-green/70'}`} />
                    <span className="text-[0.58rem] uppercase tracking-widest font-semibold text-muted/90">
                      {group.title}
                    </span>
                  </div>
                  <div className="rounded-md border border-border/70 bg-surface/30 divide-y divide-border/50 overflow-hidden flex-1">
                    {group.checks.map(c => (
                      <div key={c.name} className="px-2.5 py-1.5 flex flex-col gap-0.5">
                        <div className="flex items-center justify-between gap-2 text-[0.74rem]">
                          <span className="text-text/90 min-w-0 truncate" title={c.label}>{c.label}</span>
                          <span
                            className={`shrink-0 inline-flex items-center gap-1 text-[0.64rem] font-semibold uppercase tracking-wide ${
                              checkTone(c).text
                            }`}
                          >
                            <span
                              className={`inline-flex items-center justify-center size-3.5 rounded-full text-[0.55rem] leading-none ${
                                checkTone(c).badge
                              }`}
                              aria-hidden
                            >
                              {checkTone(c).icon}
                            </span>
                            {checkTone(c).label}
                          </span>
                        </div>
                        {!c.passed && c.message && (
                          <span className={`${isSkippedCheck(c) ? 'text-amber-500/90' : 'text-red/90'} text-[0.66rem] leading-snug wrap-break-word pl-0.5`}>
                            {c.message}
                          </span>
                        )}
                      </div>
                    ))}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}

// LiveWithdrawalStatus renders polled CEX withdrawal + mempool confirmation state.
function LiveWithdrawalStatus({
  track,
  loading,
  error,
}: {
  track: WithdrawalTrackResult | null;
  loading: boolean;
  error: string | null;
}) {
  return (
    <div className="mt-3 pt-3 border-t border-border flex flex-col gap-1.5 text-text">
      <div className="flex items-center justify-between gap-2">
        <span className="text-[0.6rem] uppercase tracking-wide text-muted">Live withdrawal</span>
        <span className="text-[0.62rem] text-muted">{loading ? 'updating…' : track ? 'live' : 'waiting…'}</span>
      </div>
      {error && <span className="text-red text-[0.68rem] wrap-break-word">{error}</span>}
      {!track && !error && <span className="text-muted">Awaiting first status update…</span>}
      {track && (
        <>
          <div className="flex justify-between gap-2"><span className="text-muted">CEX status</span><span className="mono-nums">{cexStatusLabel(track.cex_status)}</span></div>
          {track.tx_hash && (
            <div className="flex justify-between gap-2">
              <span className="text-muted">Tx hash</span>
              <a
                className="mono-nums truncate max-w-40 text-accent hover:underline"
                href={`https://mempool.space/tx/${track.tx_hash}`}
                target="_blank"
                rel="noreferrer"
                title={track.tx_hash}
              >
                {track.tx_hash}
              </a>
            </div>
          )}
          {track.mempool && (
            <>
              <div className="flex justify-between gap-2"><span className="text-muted">On-chain</span><span className="mono-nums">{track.mempool.status_label}</span></div>
              {track.mempool.confirmed && (
                <div className="flex justify-between gap-2"><span className="text-muted">Confirmations</span><span className="mono-nums">{track.mempool.confirmations}</span></div>
              )}
            </>
          )}
        </>
      )}
    </div>
  );
}

function HeaderFact({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex flex-col gap-0.5">
      <span className="text-[0.58rem] uppercase tracking-wide text-muted">{label}</span>
      <span className="text-[0.74rem] text-text font-medium">{children}</span>
    </div>
  );
}

// LiveHedgePosition renders the streamed risk view of the open hedge. `position`
// comes from useHedgeStream; `socketConnected` is the browser↔server link, while
// `position.connected` is the upstream exchange feed health.
function LiveHedgePosition({ position, socketConnected }: { position: HedgePositionUpdate | null; socketConnected: boolean }) {
  const upstreamUp = position?.connected ?? false;
  const dotClass = upstreamUp ? 'bg-green' : socketConnected ? 'bg-amber-400' : 'bg-red';
  const statusText = upstreamUp ? 'live' : socketConnected ? 'connecting…' : 'disconnected';
  const cur = position?.currency || 'USD';

  return (
    <div className="mt-3 pt-3 border-t border-border flex flex-col gap-1.5 text-text">
      <div className="flex items-center justify-between gap-2">
        <span className="text-[0.6rem] uppercase tracking-wide text-muted">Live position</span>
        <span className="flex items-center gap-1.5 text-[0.62rem] text-muted">
          <span className={`inline-block w-1.5 h-1.5 rounded-full ${dotClass}`} />
          {statusText}
          {position?.error && <span className="text-red truncate max-w-32" title={position.error}>· {position.error}</span>}
        </span>
      </div>
      {!position ? (
        <span className="text-muted">Awaiting first update…</span>
      ) : (
        <>
          <div className="flex justify-between gap-2"><span className="text-muted">Side</span><span className="mono-nums">{position.side}</span></div>
          <div className="flex justify-between gap-2"><span className="text-muted">Size</span><span className="mono-nums">{fmtBtc(position.size_btc)} BTC</span></div>
          <div className="flex justify-between gap-2"><span className="text-muted">Entry</span><span className="mono-nums">{fmtFiat(position.entry_price, cur)}</span></div>
          <div className="flex justify-between gap-2"><span className="text-muted">Mark</span><span className="mono-nums">{fmtFiat(position.mark_price, cur)}</span></div>
          {position.liquidation_price != null && position.liquidation_price > 0 && (
            <div className="flex justify-between gap-2"><span className="text-muted">Liquidation</span><span className="mono-nums">{fmtFiat(position.liquidation_price, cur)}</span></div>
          )}
          <div className="flex justify-between gap-2"><span className="text-muted">Unrealized PnL</span><span className={`mono-nums ${position.unrealized_pnl >= 0 ? 'text-green' : 'text-red'}`}>{fmtFiat(position.unrealized_pnl, cur)}</span></div>
          <div className="flex justify-between gap-2"><span className="text-muted">Margin</span><span className="mono-nums">{fmtFiat(position.margin, cur)}</span></div>
          {position.funding_rate != null && position.funding_rate !== 0 && (
            <div className="flex justify-between gap-2"><span className="text-muted">Funding</span><span className="mono-nums">{(position.funding_rate * 100).toFixed(4)}%</span></div>
          )}
        </>
      )}
    </div>
  );
}

export function TradeTracingPanel({
  offer,
  tradeMode = 'hedgefull_single_collateral',
  manualSelection = DEFAULT_MANUAL_ROUTE_SELECTION,
  sizeMode: controlledSizeMode,
  onSizeModeChange,
}: {
  offer: Offer;
  tradeMode?: TradeMode;
  manualSelection?: ManualRouteSelection;
  sizeMode?: SizeMode;
  onSizeModeChange?: (mode: SizeMode) => void;
}) {
  const { filters } = useFilters();
  const hasCapped = hasCappedScenario(offer);
  const hasMin = hasMinScenario(offer);
  const cappedBtc = getCappedTradeSizeBtc(offer);
  const minBtc = getMinTradeSizeBtc(offer) ?? getBtcMin(offer);
  const cappedAvailable = hasCapped && (minBtc == null || (cappedBtc != null && minBtc <= cappedBtc));
  // Uncontrolled default: capped when it applies; otherwise max position size.
  // When the parent drives sizeMode (Insights live + manual route), stay in sync.
  const [uncontrolledSizeMode, setUncontrolledSizeMode] = useState<SizeMode>(() => (cappedAvailable ? 'capped' : 'full'));
  const sizeMode = controlledSizeMode ?? uncontrolledSizeMode;
  const setSizeMode = onSizeModeChange ?? setUncontrolledSizeMode;
  const resolvedRoute = offer.metadata?.resolved_route;
  const isHedgeless = (resolvedRoute?.trade_mode ?? tradeMode) === 'hedgeless_double_collateral';
  const isBisq = offer.exchange?.toLowerCase() === 'bisq';
  const requiresQuote = !isBisq && offer.exchange.toLowerCase() !== 'bisq2';
  const [quote, setQuote] = useState<ExecutionQuote | null>(null);
  const [quoteAttempt, setQuoteAttempt] = useState(0);
  const [chosenMethod, setChosenMethod] = useState('');

  const { breakdown: bd, abortCost, effectiveMode } = useMemo(
    () => resolveTradeBreakdown(offer, sizeMode, tradeMode, manualSelection),
    [offer, sizeMode, tradeMode, manualSelection],
  );
  const tradeCapital = bd?.capital ?? null;
  const refPrice = getRefPrice(offer);
  const fiatCurrency = offer.pricing?.fiat_currency ?? 'EUR';
  const isAsk = offer.direction === 'ask';
  const isRobosats = offer.exchange.toLowerCase() === 'robosats';
  const directionLabel = isRobosats
    ? (isAsk ? 'Buy BTC on RoboSats' : 'Sell BTC on RoboSats')
    : (isAsk ? 'Sell on DEX' : 'Buy on DEX');
  const isLightningRoute = (quote?.resolved_route ?? resolvedRoute)?.settlement === 'onchain_swap';
  const routeCex = bd?.route_cex ?? '';
  // This immutable snapshot is the Unified API's execution decision. Display
  // breakdowns (including manual what-if route choices) are deliberately not
  // a source for settlement or execution fees.
  const hasResolvedExecutionRoute = !!resolvedRoute?.settlement;
  // The route resolution reasons are written for the operator ("save a positive
  // fiat amount"); public viewers cannot act on them.
  const routeUnavailableMessage = isPublicEdition()
    ? PUBLIC_TRADING_UNAVAILABLE
    : offer.metadata?.route_resolution?.reason
      ?? 'This offer has no resolved execution route. Refresh or recompute it in the Unified API before trading.';
  const cexLabel = routeCex ? routeCex.charAt(0).toUpperCase() + routeCex.slice(1) : '—';
  const netPremium = bd?.estimated_profit_pct ?? null;
  const btcMin = getBtcMin(offer);
  const btcMax = getBtcMax(offer);

  const defaultBtc = bd?.btc_amount ?? btcMax ?? btcMin ?? 0;
  const canUseFiat = refPrice != null && refPrice > 0;

  // Bind an explicit payment method before requesting a sized quote.
  const resolvedPaymentMethod = useMemo(() => {
    const methods = offer.payment_methods ?? [];
    if (methods.length === 1) return methods[0];
    if (filters.payment && methods.includes(filters.payment)) return filters.payment;
    return requiresQuote && methods.includes(chosenMethod) ? chosenMethod : '';
  }, [offer.payment_methods, filters.payment, requiresQuote, chosenMethod]);

  const [unit, setUnit] = useState<Unit>('btc');
  const [draft, setDraft] = useState<string>(() => fmtBtc(defaultBtc));
  const [submit, setSubmit] = useState<SubmitState>({ phase: 'idle' });
  const [hedgeSubmit, setHedgeSubmit] = useState<HedgeState>({ phase: 'idle' });
  const [walletSubmit, setWalletSubmit] = useState<WalletState>({ phase: 'idle' });
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [checks, setChecks] = useState<ChecksState>({ phase: 'idle' });
  const [quoteError, setQuoteError] = useState<ShownError | null>(null);
  const checksSeq = useRef(0);
  const [checkedQuoteID, setCheckedQuoteID] = useState<string | null>(null);
  const [quoteNow, setQuoteNow] = useState(() => Date.now());
  const [admitted, setAdmitted] = useState<{ id: number; status: string; reason?: string } | null>(null);
  const submitting = useRef(false);
  // One idempotency key per trade intent (offer + route + quote). A retry of
  // the same confirmation replays the owning trade server-side instead of
  // trading twice; a new intent (or a finished trade) mints a fresh key.
  const tradeIntentRef = useRef<{ intent: string; key: string } | null>(null);
  // The last Bisq quote response, tagged with the request it answers; the
  // effective bisqQuote is derived from it once quotePayload is known.
  const [bisqQuoteResult, setBisqQuoteResult] = useState<(BisqQuoteState & { key: string }) | null>(null);
  const recoveryKey = `bisq-acceptance:${offer.offer_id ?? ''}`;
  // The saved Bisq acceptance for this offer, tagged with the storage key it
  // was read for. When the offer (and so the key) changes, it is re-read during
  // render, which replaces the effect that synced it after the commit.
  const [savedBisq, setSavedBisq] = useState(() => readSavedBisq(recoveryKey));
  if (savedBisq.storageKey !== recoveryKey) setSavedBisq(readSavedBisq(recoveryKey));
  const pendingBisq = savedBisq.storageKey === recoveryKey ? savedBisq.request : null;
  const submittingBisq = useRef(false);

  useEffect(() => {
    const timer = window.setInterval(() => setQuoteNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  useEffect(() => {
    if (!admitted?.id) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const poll = async () => {
      try {
        const tx = await fetchMMTransaction(admitted.id);
        if (cancelled) return;
        const progress = tx.robosats as { phase?: string; chat_sent?: boolean; last_error?: string; chat_error?: string } | undefined;
        setAdmitted({ id: admitted.id, status: `${tx.status}${progress?.phase ? ` · ${progress.phase}` : ''}${progress?.chat_sent ? ' · chat sent' : ''}`, reason: String(tx.status_reason ?? progress?.last_error ?? progress?.chat_error ?? '') });
        if (tx.transaction_complete === true) return;
      } catch { /* Retry reads; never resubmit the trade on a polling failure. */ }
      if (!cancelled) timer = setTimeout(poll, 5000);
    };
    void poll();
    return () => { cancelled = true; if (timer) clearTimeout(timer); };
  }, [admitted?.id]);
  const [expectedLndAddress, setExpectedLndAddress] = useState<string | null>(null);
  const [activeTab, setActiveTab] = useState<Tab>('preview');
  const routeIdentity = JSON.stringify(resolvedRoute ?? null);
  const previousRouteIdentity = useRef(routeIdentity);

  useEffect(() => {
    if (previousRouteIdentity.current === routeIdentity) return;
    previousRouteIdentity.current = routeIdentity;
    setChecks({ phase: 'idle' });
  }, [routeIdentity]);

  // Only stream the live hedge position while the Hedge tab is open, so merely
  // previewing an offer doesn't spin up the upstream exchange feeds. Prefer the
  // venue from an opened hedge, falling back to the offer's breakdown venue.
  const liveHedgeVenue = activeTab === 'hedge'
    ? (hedgeSubmit.result?.venue ?? bd?.hedge?.venue ?? null)
    : null;
  const { position: livePosition, connected: liveSocketConnected } = useHedgeStream(liveHedgeVenue);

  const walletTrackActive = activeTab === 'wallet' && walletSubmit.phase === 'done' && !!walletSubmit.result?.withdrawal_id;
  const walletProvider = walletSubmit.result?.provider ?? routeCex;
  const { track: withdrawalTrack, loading: withdrawalTrackLoading, error: withdrawalTrackError } = useWithdrawalTrack(
    walletTrackActive,
    walletProvider,
    walletSubmit.result?.withdrawal_id ?? null,
    walletSubmit.result?.client_request_id ?? null,
  );

  const receivingAddress =
    walletSubmit.result?.wallet_address
    ?? expectedLndAddress
    ?? checks.report?.lnd_withdraw_address
    ?? null;

  // Accepted Bisq trades and hedgeless pool restoration continue after HTTP 202.
  // Poll the persisted transaction; a transient read error is safe to retry.
  useEffect(() => {
    const transactionId = walletSubmit.transactionId;
    if (!transactionId || walletSubmit.phase !== 'done') return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const poll = async () => {
      try {
        const tx = await fetchMMTransaction(transactionId);
        if (cancelled || !tx) return;
        setWalletSubmit(previous => ({
          ...previous,
          txStatus: tx.status,
          poolRefill: previous.poolRefill
            ? { ...previous.poolRefill, target_btc: tx.btc_pool_target_btc ?? previous.poolRefill.target_btc, status: tx.btc_pool_refill_status ?? previous.poolRefill.status }
            : undefined,
        }));
        const review = /NeedsReview$/.test(tx.status);
        const poolDone = tx.btc_pool_refill_status === 'restored' || tx.btc_pool_refill_status === 'needs_review';
        if (review || (isHedgeless ? poolDone : tx.status === 'DexPositionTaken')) return;
      } catch {
        // Retry transient transaction fetch failures; the endpoint has no side effects.
      }
      if (!cancelled) timer = setTimeout(poll, 5000);
    };
    void poll();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, [isHedgeless, walletSubmit.phase, walletSubmit.transactionId]);

  // Canonical BTC amount derived from the current input + unit.
  const amountBtc = useMemo(() => {
    const parsed = parseFloat(draft.replace(',', '.'));
    if (!Number.isFinite(parsed) || parsed <= 0) return 0;
    if (unit === 'fiat') return canUseFiat ? parsed / refPrice! : 0;
    return parsed;
  }, [draft, unit, canUseFiat, refPrice]);

  const clampedBtc = clamp(amountBtc, btcMin, btcMax);
  const bisqInputIdentity = JSON.stringify([offer.offer_id, clampedBtc, routeIdentity, resolvedPaymentMethod]);
  const outOfBounds = amountBtc > 0 && clampedBtc !== amountBtc;
  const estFiat = canUseFiat ? clampedBtc * refPrice! : null;

  function toggleUnit(next: Unit) {
    if (next === unit) return;
    if (next === 'fiat' && !canUseFiat) return;
    // Convert the current canonical BTC amount into the new unit's display string.
    if (next === 'fiat') {
      setDraft(amountBtc > 0 && canUseFiat ? (amountBtc * refPrice!).toFixed(2) : '');
    } else {
      setDraft(amountBtc > 0 ? fmtBtc(amountBtc) : '');
    }
    setUnit(next);
  }

  // Switches which precomputed scenario (max position size, the fiat-capped
  // size, or the offer's minimum amount) is previewed, and resets the volume
  // box to that scenario's size — same convention as toggleUnit above.
  function toggleSize(mode: SizeMode) {
    if (mode === sizeMode) return;
    setSizeMode(mode);
    const sizeBd = resolveTradeBreakdown(offer, mode, tradeMode, manualSelection).breakdown;
    const nextBtc = sizeBd?.btc_amount ?? btcMax ?? btcMin ?? 0;
    if (unit === 'fiat' && canUseFiat) {
      setDraft(nextBtc > 0 ? (nextBtc * refPrice!).toFixed(2) : '');
    } else {
      setDraft(nextBtc > 0 ? fmtBtc(nextBtc) : '');
    }
  }

  // Keep the volume draft aligned when the parent changes size scenario (e.g. Size
  // toggle in the expanded live offer) without going through toggleSize. Only
  // re-sync when the controlled scenario or resolved trade size changes; done
  // during render (React's "adjust state when a prop changes"), not in an effect.
  const draftSyncKey = controlledSizeMode == null ? null : `${controlledSizeMode}|${effectiveMode}|${bd?.btc_amount ?? ''}`;
  const [syncedDraftKey, setSyncedDraftKey] = useState<string | null | undefined>(undefined);
  if (draftSyncKey !== syncedDraftKey) {
    setSyncedDraftKey(draftSyncKey);
    if (draftSyncKey != null) {
      const nextBtc = bd?.btc_amount ?? btcMax ?? btcMin ?? 0;
      if (unit === 'fiat' && canUseFiat) {
        setDraft(nextBtc > 0 ? (nextBtc * refPrice!).toFixed(2) : '');
      } else {
        setDraft(nextBtc > 0 ? fmtBtc(nextBtc) : '');
      }
    }
  }

  const canTrade = !!resolvedRoute?.provider
    && resolvedRoute.btc_amount > 0
    && resolvedRoute.required_capital > 0
    && (isHedgeless || !!resolvedRoute.hedge_venue)
    && hasResolvedExecutionRoute
    && amountBtc > 0 && !admitted
    && (!isBisq || !pendingBisq)
    && submit.phase !== 'submitting';
  const quotePaymentMethod = checks.phase === 'done' && checks.report?.ok
    ? resolvedPaymentMethod || checks.report.resolved_payment_method || '' : '';
  const quotePayload = confirmOpen && isBisq && resolvedRoute && quotePaymentMethod ? JSON.stringify({
    offer_id: offer.offer_id ?? '', btc_amount: clampedBtc,
    trade_mode: resolvedRoute.trade_mode, payment_method: quotePaymentMethod,
    fiat_currency: resolvedRoute.fiat_currency, provider: resolvedRoute.provider,
    resolved_route: resolvedRoute,
    selected_offer: { offer_id: offer.offer_id, exchange: offer.exchange, metadata: offer.metadata },
  }) : '';
  // The live Bisq quote: idle without a payload, loading until the response for
  // this exact payload and input arrives, then that response (done or error).
  const bisqQuoteKey = quotePayload ? `${quotePayload}|${bisqInputIdentity}` : '';
  const bisqQuote: BisqQuoteState = !quotePayload
    ? { phase: 'idle' }
    : bisqQuoteResult?.key === bisqQuoteKey ? bisqQuoteResult : { phase: 'loading' };
  const checksPassed = checks.phase === 'done'
    && !!checks.report?.ok
    && (!isHedgeless || !!checks.report.checks.some(c => c.name === 'liquidity_pool' && c.passed))
    && (!isLightningRoute || !!checks.report.checks.some(c => (c.name === 'lightning_liquidity' || c.name === 'lsp_channel') && c.passed))
    && (!isBisq || (bisqQuote.phase === 'done' && bisqQuote.inputIdentity === bisqInputIdentity && !!bisqQuote.quote && Date.parse(bisqQuote.quote.expires_at) > quoteNow));
  const quoteFresh = !!quote?.quote_id && Date.parse(quote.expires_at) > quoteNow && quote.executable
    && !!quote.resolved_route && quote.resolved_route.net_premium_percent > 0
    && quote.resolved_route.trade_mode === resolvedRoute?.trade_mode
    && quote.btc_amount === quote.resolved_route.btc_amount
    && quote.fiat_amount === quote.resolved_route.fiat_amount
    && quote.payment_method === resolvedPaymentMethod;
  const canConfirm = checksPassed && !admitted && (!requiresQuote || (
    checkedQuoteID === quote?.quote_id && quoteFresh && !quoteError
  ));
  const confirmBtc = quote?.btc_amount ?? clampedBtc;
  const confirmFiat = quote?.fiat_amount ?? estFiat;

  const quoteInputKey = `${offer.id}|${offer.offer_id ?? ''}|${offer.venue_coordinator_id ?? ''}|${offer.exchange}|${unit}|${draft}|${resolvedPaymentMethod}|${routeIdentity}|${quoteAttempt}`;

  // The input whose quote request last settled (see quoteLoading below).
  const [quoteSettledKey, setQuoteSettledKey] = useState<string | null>(null);
  // A new quote input drops the previous quote and check results, during render.
  const [quoteResetKey, setQuoteResetKey] = useState(quoteInputKey);
  if (quoteResetKey !== quoteInputKey) {
    setQuoteResetKey(quoteInputKey);
    setQuote(null);
    setQuoteError(null);
    setQuoteSettledKey(null);
    setChecks({ phase: 'idle' });
    setCheckedQuoteID(null);
  }
  // ...and invalidates any pre-trade check still in flight for the old input.
  // A ref cannot change during render, so this part stays an effect.
  useEffect(() => {
    ++checksSeq.current;
  }, [quoteInputKey]);

  // The quote is loading while a quote is wanted for the current input and its
  // response has not arrived; quoteSettledKey is the input of the last response.
  const draftAmount = Number(draft.replace(',', '.'));
  const wantsQuote = requiresQuote && !!resolvedPaymentMethod && Number.isFinite(draftAmount) && draftAmount > 0 && hasResolvedExecutionRoute;
  const quoteLoading = wantsQuote && quoteSettledKey !== quoteInputKey;

  useEffect(() => {
    if (!wantsQuote) return;
    let cancelled = false;
    const key = quoteInputKey;
    const timer = window.setTimeout(() => {
      void createExecutionQuote({
        offer_db_id: offer.id,
        offer_id: offer.offer_id ?? undefined,
        exchange: offer.exchange,
        venue_coordinator_id: offer.venue_coordinator_id,
        amount: draft.replace(',', '.'),
        unit,
        payment_method: resolvedPaymentMethod || undefined,
      }).then(next => {
        if (cancelled) return;
        const requested = unit === 'btc' ? next.btc_amount : next.fiat_amount;
        if (next.executable && (!next.resolved_route || !next.quote_id || next.payment_method !== resolvedPaymentMethod
          || next.resolved_route.trade_mode !== resolvedRoute?.trade_mode
          || next.resolved_route.btc_amount !== next.btc_amount || next.resolved_route.fiat_amount !== next.fiat_amount
          || requested !== draftAmount || !(next.resolved_route.net_premium_percent > 0))) {
          throw new Error('The quote does not match your input or has no positive net premium. Check the amount and request a fresh quote.');
        }
        setQuote(next);
        setQuoteError(next.executable ? null : { message: next.blocked_reason || 'This amount has no executable route. Try another amount or offer.' });
        setQuoteSettledKey(key);
      }).catch(err => {
        if (cancelled) return;
        setQuote(null);
        setQuoteError(toShownError(err));
        setQuoteSettledKey(key);
      });
    }, 300);
    return () => { cancelled = true; window.clearTimeout(timer); };
  }, [wantsQuote, quoteInputKey, offer.id, offer.offer_id, offer.venue_coordinator_id, offer.exchange, unit, draft, draftAmount, resolvedPaymentMethod, resolvedRoute?.trade_mode]);

  // Opening the confirm dialog immediately kicks off the (read-only) pre-trade checks
  // so their results are shown in the same card before the operator confirms.
  function openConfirm() {
    if (!hasResolvedExecutionRoute) return;
    setConfirmOpen(true);
  }

  function closeConfirm() {
    ++checksSeq.current;
    setConfirmOpen(false);
    setChecks({ phase: 'idle' });
  }

  useEffect(() => {
    if (!confirmOpen) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') closeConfirm();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [confirmOpen]);

  async function runPreTradeChecks() {
    const seq = ++checksSeq.current;
    const checkedID = quote?.quote_id ?? null;
    setCheckedQuoteID(null);
    const route = quote?.resolved_route ?? resolvedRoute;
    if (!route?.settlement) {
      setChecks({ phase: 'error', error: { message: routeUnavailableMessage } });
      return;
    }
    setChecks({ phase: 'running' });
    try {
      const report = await cexPreTradeCheck({
        quote_id: quote?.quote_id,
        payment_method: resolvedPaymentMethod || undefined,
        payment_methods: offer.payment_methods ?? undefined,
        dex: offer.exchange,
        resolved_route: route,
      });
      if (checksSeq.current !== seq) return;
      setCheckedQuoteID(checkedID);
      setChecks({ phase: 'done', report });
      if (report.lnd_withdraw_address) {
        setExpectedLndAddress(report.lnd_withdraw_address);
      }
    } catch (err) {
      if (checksSeq.current !== seq) return;
      setChecks({ phase: 'error', error: toShownError(err) });
    }
  }

  // Re-run when confirm opens or the effective execution quote / route changes.
  // A pre-trade check only authorizes the specific quote that it checked.
  useEffect(() => {
    if (!confirmOpen || !hasResolvedExecutionRoute || (requiresQuote && !quoteFresh)) return;
    // Started from a zero-delay timer, so the checks' state changes (running,
    // then the result) come from a callback and not from the effect body.
    const pendingChecks = checksSeq;
    const timer = window.setTimeout(() => { void runPreTradeChecks(); }, 0);
    return () => { window.clearTimeout(timer); ++pendingChecks.current; };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [
    confirmOpen,
    requiresQuote,
    isHedgeless,
    isLightningRoute,
    resolvedPaymentMethod,
    offer.exchange,
    hasResolvedExecutionRoute,
    routeIdentity,
    quote?.quote_id,
    quoteFresh,
  ]);

  useEffect(() => {
    if (!quotePayload) return;
    let cancelled = false;
    const key = bisqQuoteKey;
    const inputIdentity = bisqInputIdentity;
    const timer = setTimeout(() => { void quoteBisqExecution(JSON.parse(quotePayload)).then(quote => {
      if (!cancelled) setBisqQuoteResult({ key, phase: 'done', quote, inputIdentity });
    }).catch(err => {
      if (!cancelled) setBisqQuoteResult({ key, phase: 'error', error: toShownError(err) });
    }); }, 350);
    return () => { cancelled = true; clearTimeout(timer); };
  }, [quotePayload, bisqInputIdentity, bisqQuoteKey]);

  useEffect(() => {
    if (!bisqQuoteResult || bisqQuoteResult.phase !== 'done' || !bisqQuoteResult.quote) return;
    const { key } = bisqQuoteResult;
    const delay = Date.parse(bisqQuoteResult.quote.expires_at) - Date.now();
    const timer = setTimeout(() => setBisqQuoteResult({ key, phase: 'error', error: { message: 'This Bisq quote expired (quotes last 60 seconds). Close and reopen the confirmation for a fresh quote.' } }), Math.min(Math.max(0, delay), 2_147_483_647));
    return () => clearTimeout(timer);
  }, [bisqQuoteResult]);

  async function submitBisqAcceptance(pending: BisqAcceptance) {
    if (submittingBisq.current) return;
    submittingBisq.current = true;
    setConfirmOpen(false);
    setSubmit({ phase: 'submitting' });
    try {
      // Persist before the request. If storage is unavailable, do not start a
      // financial workflow whose lost response could not survive a page reload.
      window.localStorage.setItem(recoveryKey, JSON.stringify(pending));
      setSavedBisq({ storageKey: recoveryKey, request: pending });
      const result = await acceptBisqExecution(pending);
      if (!result.accepted || !result.transaction_id) throw new Error('The Taker Controller answered without confirming the Bisq acceptance. Use "Recover saved request" to fetch the real result before trying anything else.');
      setSubmit({ phase: 'done' });
      setHedgeSubmit({ phase: 'done' });
      setWalletSubmit({ phase: 'done', transactionId: result.transaction_id, accepted: true, txStatus: result.stage });
      setActiveTab('wallet');
      // Keep the saved key for reload recovery. A retry returns the same trade.
    } catch (err) {
      const failure = toShownError(err);
      // Only an explicit expiry response proves this request was never accepted.
      const neverAccepted = (failure.code != null && BISQ_NEVER_ACCEPTED_CODES.has(failure.code)) || BISQ_NEVER_ACCEPTED_MESSAGES.has(failure.message);
      const shown = neverAccepted ? failure : withUnknownOutcomeWarning(failure);
      setSubmit({ phase: 'error', error: shown });
      setWalletSubmit({ phase: 'error', error: shown });
      if (neverAccepted) {
        window.localStorage.removeItem(recoveryKey);
        setSavedBisq({ storageKey: recoveryKey, request: null });
      }
    } finally { submittingBisq.current = false; }
  }

  async function runTrade() {
    if (isBisq) {
      if (!resolvedRoute?.settlement || (!isHedgeless && !resolvedRoute.hedge_venue)) return;
      if (!canConfirm || !bisqQuote.quote?.quote_id || pendingBisq || Date.parse(bisqQuote.quote.expires_at) <= Date.now()) return;
      await submitBisqAcceptance({ quote_id: bisqQuote.quote.quote_id, idempotency_key: crypto.randomUUID() });
      return;
    }
    const route = requiresQuote ? quote?.resolved_route : resolvedRoute;
    if (!canConfirm || submitting.current || !route?.settlement || (!isHedgeless && !route.hedge_venue)) return;
    if (requiresQuote && (!quote || Date.parse(quote.expires_at) <= Date.now())) return;
    submitting.current = true;

    setConfirmOpen(false);
    setChecks({ phase: 'idle' });
    setSubmit({ phase: 'submitting' });
    setHedgeSubmit({ phase: 'submitting' });
    setWalletSubmit({ phase: 'submitting' });
    setActiveTab('spot');

    // Pay with the method the pre-trade checks validated: the explicit choice
    // when there is one, else the backend's priority pick echoed in the report.
    const tradePaymentMethod = quote?.payment_method || resolvedPaymentMethod || (checks.phase === 'done' ? checks.report?.resolved_payment_method ?? '' : '');

    const tradeIntent = `${offer.id ?? ''}|${routeIdentity}|${quote?.quote_id ?? ''}`;
    let tradeKey = tradeIntentRef.current?.intent === tradeIntent ? tradeIntentRef.current.key : '';
    if (!tradeKey) {
      tradeKey = crypto.randomUUID();
      tradeIntentRef.current = { intent: tradeIntent, key: tradeKey };
    }

    try {
      const result = await cexTradeflow({
        idempotency_key: tradeKey,
        quote_id: quote?.quote_id,
        provider: route.provider,
        market_side: route.market_side,
        btc_amount: route.btc_amount,
        fiat_currency: route.fiat_currency,
        required_capital: route.required_capital,
        required_btc_liquidity: route.required_btc_liquidity,
        security_deposit_btc: route.security_deposit_btc,
        hedge_venue: route.hedge_venue,
        hedge_side: route.hedge_side as 'long' | 'short' | undefined,
        hedge_notional_btc: route.hedge_notional_btc,
        leverage: route.leverage,
        offer_id: offer.offer_id ?? undefined,
        dex: offer.exchange,
        fiat_amount: route.fiat_amount,
        payment_method: tradePaymentMethod || undefined,
        payment_methods: tradePaymentMethod ? undefined : offer.payment_methods ?? undefined,
        trade_mode: route.trade_mode,
        resolved_route: route,
        routing_fee_allowance_sat: route.routing_fee_allowance_sat,
        cex_withdrawal_fee_btc: route.cex_withdrawal_fee_btc,
        swap_safety_headroom_btc: route.swap_safety_headroom_btc,
        selected_offer: {
          venue_node_pubkey: offer.venue_node_pubkey,
          venue_node_name: offer.venue_node_name,
          venue_coordinator_id: (isRobosats ? quote?.venue_coordinator_id : undefined) ?? offer.venue_coordinator_id,
          source_event_id: offer.source_event_id,
          source_event_created_at: offer.source_event_created_at,
          protocol_version: offer.protocol_version,
          fiat_currency: offer.pricing?.fiat_currency,
          offer_id: offer.offer_id,
          exchange: offer.exchange,
          direction: offer.direction,
          price: offer.price,
          btc_min: offer.btc_min,
          btc_max: offer.btc_max,
          quote_id: quote?.quote_id,
          max_bond_sat: isRobosats ? quote?.max_bond_sat : undefined,
          max_escrow_sat: isRobosats ? quote?.max_escrow_sat : undefined,
          metadata: offer.metadata,
        },
      });
      // The request landed: every exit below reports this trade, so a later
      // trade for the same offer mints a fresh key. Errors keep the key for
      // a same-confirmation retry.
      tradeIntentRef.current = null;
      if ('status_url' in result) {
        setAdmitted({ id: result.transaction_id, status: 'Admitted — awaiting execution' });
        setSubmit({ phase: 'idle' });
        setHedgeSubmit({ phase: 'idle' });
        setWalletSubmit({ phase: 'idle' });
        return;
      }
      if ('accepted' in result && result.accepted) {
        setSubmit({ phase: 'done' });
        setHedgeSubmit({ phase: 'done' });
        setWalletSubmit({
          phase: 'done',
          transactionId: result.transaction_id,
          accepted: true,
          txStatus: result.stage || 'accepted',
        });
        setActiveTab('wallet');
        return;
      }
      setSubmit({ phase: 'done', result: result.spot_buy });
      setHedgeSubmit({ phase: 'done', result: result.hedge, funding: result.dex_funding });
      setWalletSubmit({
        phase: 'done',
        result: result.withdrawal,
        transactionId: result.transaction_id,
        poolRefill: result.pool_refill,
      });
      setActiveTab('spot');
    } catch (err) {
      const failure = withUnknownOutcomeWarning(toShownError(err));
      const failedLeg = TRADE_LEGS.find(leg => leg === failure.leg);
      if (!failedLeg) {
        // Nothing reports a leg when the trade was refused before it started.
        const notStarted: ShownError = { message: 'Not started: the trade was stopped before this step (see the Spot tab).' };
        setSubmit({ phase: 'error', error: failure });
        setHedgeSubmit({ phase: 'error', error: notStarted });
        setWalletSubmit({ phase: 'error', error: notStarted });
        setActiveTab('spot');
        return;
      }
      // Earlier legs completed, the failed leg carries the message, later legs never ran.
      const failedIndex = TRADE_LEGS.indexOf(failedLeg);
      const stateFor = (leg: TradeLeg) => {
        const index = TRADE_LEGS.indexOf(leg);
        if (index < failedIndex) return { phase: 'done' as const, note: `The ${LEG_LABEL[leg]} went through. The ${LEG_LABEL[failedLeg]} failed afterwards; see its tab.` };
        if (index === failedIndex) return { phase: 'error' as const, error: failure };
        return { phase: 'error' as const, error: { message: `Not started because the ${LEG_LABEL[failedLeg]} failed.` } };
      };
      setSubmit(stateFor('spot'));
      setHedgeSubmit(stateFor('hedge'));
      const wallet = stateFor('withdrawal');
      setWalletSubmit(wallet.phase === 'done' ? { phase: 'error', error: { message: wallet.note } } : wallet);
      setActiveTab(LEG_TAB[failedLeg]);
    } finally {
      submitting.current = false;
    }
  }

  return (
    <div className="flex flex-col h-full min-h-0">
      {admitted && <div role="status" className="p-2 mb-2 text-xs border border-border rounded">
        Transaction #{admitted.id}: {admitted.status}
        {admitted.reason && <p>{admitted.reason}</p>}
        <p>Admission is not a fill or funding confirmation. Do not submit a second trade while this job is active.</p>
      </div>}
      {isBisq && submit.phase === 'error' && !pendingBisq && submit.error && <div role="alert" className="text-xs"><ErrorText error={submit.error} /></div>}
      {isBisq && pendingBisq && !walletSubmit.transactionId && (
        <div role="status" className="rounded-md border border-border p-2 text-xs">
          A Bisq acceptance request is saved. Recover its result before starting another trade.
          <button type="button" disabled={submit.phase === 'submitting'} onClick={() => void submitBisqAcceptance(pendingBisq)} className="ml-2 underline">Recover saved request</button>
          {submit.phase === 'error' && submit.error && <ErrorText error={submit.error} className="mt-1" />}
        </div>
      )}
      <div className="flex items-center justify-between mb-2 shrink-0">
        <h3 className="text-[0.65rem] uppercase tracking-widest font-semibold text-muted">Trade Tracing</h3>
        <span className={`text-[0.6rem] font-semibold px-1.5 py-0.5 rounded ${isAsk ? 'bg-orange-900/30 text-orange-400' : 'bg-blue-900/30 text-blue-400'}`}>
          {isAsk ? 'Ask side' : 'Bid side'}
        </span>
      </div>

      {/* Single tabbed card filling all remaining space */}
      <div className="flex-1 min-h-0 bg-bg border border-border rounded-md flex flex-col">
        {/* Tab bar */}
        <div className="flex items-center gap-0 border-b border-border shrink-0">
          {([
            { id: 'preview' as Tab, label: 'Preview', dot: 'idle' as const },
            { id: 'spot'    as Tab, label: isHedgeless ? 'Refill' : 'Spot', dot: submit.phase },
            { id: 'hedge'   as Tab, label: isHedgeless ? 'DEX funding' : 'Hedge', dot: hedgeSubmit.phase },
            { id: 'wallet'  as Tab, label: isHedgeless ? 'Pool' : 'Wallet', dot: walletSubmit.phase },
          ] satisfies { id: Tab; label: string; dot: string }[]).map(({ id, label, dot }) => (
            <button
              key={id}
              type="button"
              onClick={() => setActiveTab(id)}
              className={`relative flex items-center gap-1.5 px-3 py-2 text-[0.65rem] font-semibold tracking-wide transition-colors border-b-2 -mb-px ${activeTab === id ? 'border-accent text-accent' : 'border-transparent text-muted hover:text-text'}`}
            >
              {label}
              {dot === 'submitting' && (
                <span className="w-1.5 h-1.5 rounded-full bg-accent animate-pulse" />
              )}
              {dot === 'done' && (
                <span className="w-1.5 h-1.5 rounded-full bg-green" />
              )}
              {dot === 'error' && (
                <span className="w-1.5 h-1.5 rounded-full bg-red" />
              )}
            </button>
          ))}
        </div>

        {/* Tab content */}
        <div className="flex-1 min-h-0 overflow-y-auto p-2.5 text-[0.72rem]">
          {activeTab === 'preview' && (
            <div className="flex flex-col gap-2">
              {/* Facts grid */}
              <div className="grid grid-cols-3 gap-x-3 gap-y-1.5">
                <HeaderFact label="Direction">{directionLabel}</HeaderFact>
                <HeaderFact label="DEX"><ExchangeTag exchange={offer.exchange} /></HeaderFact>
                <HeaderFact label={manualSelection.spot === 'auto' ? 'Best CEX' : 'Spot CEX'}>{cexLabel}</HeaderFact>
                <HeaderFact label="Payment">{offer.payment_methods?.join(', ') ?? '—'}</HeaderFact>
                <HeaderFact label="Net premium">
                  <span className={premiumClass(netPremium)}>{netPremium != null ? `${netPremium.toFixed(2)}%` : '—'}</span>
                </HeaderFact>
                <HeaderFact label="Ref price">{refPrice != null ? fmtFiat(refPrice, fiatCurrency) : '—'}</HeaderFact>
              </div>

              <div className="border-t border-border" />

              {(hasCapped || hasMin) && (
                <SizeToggle
                  mode={effectiveMode}
                  onModeChange={toggleSize}
                  fullBtc={getDisplayCostBreakdown(offer, 'full')?.btc_amount ?? btcMax}
                  cappedBtc={cappedBtc}
                  minBtc={minBtc}
                  refPrice={refPrice}
                />
              )}

              {/* Input row: unit toggles | number field | start button */}
              <div className="flex items-center gap-1.5">
                <div className="flex items-center shrink-0">
                  <button
                    type="button"
                    onClick={() => toggleUnit('btc')}
                    className={`text-[0.63rem] px-1.5 py-0.5 rounded-l-md border-y border-l font-medium transition-colors ${unit === 'btc' ? 'border-accent/60 text-accent bg-accent/10' : 'border-border text-muted hover:border-muted/60'}`}
                  >
                    BTC
                  </button>
                  <button
                    type="button"
                    onClick={() => toggleUnit('fiat')}
                    disabled={!canUseFiat}
                    className={`text-[0.63rem] px-1.5 py-0.5 rounded-r-md border font-medium transition-colors ${unit === 'fiat' ? 'border-accent/60 text-accent bg-accent/10' : 'border-border text-muted hover:border-muted/60'} ${!canUseFiat ? 'opacity-40 cursor-not-allowed' : ''}`}
                  >
                    {fiatCurrency}
                  </button>
                </div>
                <input
                  type="text"
                  inputMode="decimal"
                  value={draft}
                  onChange={e => setDraft(e.target.value)}
                  className="flex-1 min-w-0 bg-surface border border-border rounded-md px-2 py-1 text-[0.82rem] text-text mono-nums focus:outline-none focus:border-accent/60"
                  placeholder={unit === 'btc' ? '0.0' : '0'}
                />
                <button
                  type="button"
                  disabled={!canTrade}
                  onClick={openConfirm}
                  title={hasResolvedExecutionRoute ? undefined : routeUnavailableMessage}
                  className={`shrink-0 rounded-md px-3 py-1 text-[0.73rem] font-semibold transition-colors ${canTrade ? 'bg-green/15 border border-green/50 text-green hover:bg-green/25' : 'bg-surface border border-border text-muted cursor-not-allowed'}`}
                >
                  {submit.phase === 'submitting' ? 'Submitting…' : 'Start trade'}
                </button>
              </div>

              {/* Hint row */}
              <div className="flex items-center justify-between text-[0.61rem] text-muted -mt-1">
                <span>
                  {unit === 'btc'
                    ? (estFiat != null ? `≈ ${fmtFiat(estFiat, fiatCurrency)}` : '—')
                    : `≈ ${fmtBtc(clampedBtc)} BTC`}
                  {outOfBounds && <span className="text-accent ml-1">(clamped)</span>}
                </span>
                <span>
                  {btcMin != null || btcMax != null
                    ? `${btcMin != null ? fmtBtc(btcMin) : '0'}–${btcMax != null ? fmtBtc(btcMax) : '∞'} BTC`
                    : ''}
                </span>
              </div>

              {!hasResolvedExecutionRoute && (
                <div role="status" className="rounded-md border border-orange-400/35 bg-orange-400/10 px-2 py-1.5 text-[0.66rem] leading-snug text-orange-300">
                  {routeUnavailableMessage}
                </div>
              )}

              {bd && <CapitalRequiredSection capital={tradeCapital} />}
              <AbortCostSection abortCost={abortCost} refPrice={refPrice} />
            </div>
          )}
          {activeTab === 'spot' && (
            <>
              {submit.phase === 'idle' && <span className="text-muted">Submit a trade to begin.</span>}
              {submit.phase === 'submitting' && <span className="text-accent">{isHedgeless ? `Funding DEX, then buying replacement BTC on ${cexLabel}…` : `Placing market buy on ${cexLabel}…`}</span>}
              {submit.phase === 'error' && submit.error && <ErrorText error={submit.error} />}
              {submit.phase === 'done' && submit.note && <span className="text-muted">{submit.note}</span>}
              {submit.phase === 'done' && submit.result && (
                <div className="flex flex-col gap-1.5 text-text">
                  <div className="flex justify-between gap-2"><span className="text-muted">Status</span><span className="text-green font-medium">{submit.result.status || 'submitted'}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">Pair</span><span className="mono-nums">{submit.result.pair}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">BTC</span><span className="mono-nums">{fmtBtc(submit.result.requested_btc)}</span></div>
                  {submit.result.order_id && (
                    <div className="flex justify-between gap-2"><span className="text-muted">Order</span><span className="mono-nums truncate max-w-40" title={submit.result.order_id}>{submit.result.order_id}</span></div>
                  )}
                  {submit.result.execution && (
                    <>
                      <div className="flex justify-between gap-2"><span className="text-muted">Avg. rate</span><span className="mono-nums">{fmtFiat(submit.result.execution.average_rate, fiatCurrency)}</span></div>
                      <div className="flex justify-between gap-2"><span className="text-muted">Filled BTC</span><span className="mono-nums">{fmtBtc(submit.result.execution.filled_btc)}</span></div>
                      <div className="flex justify-between gap-2"><span className="text-muted">Filled {fiatCurrency}</span><span className="mono-nums">{fmtFiat(submit.result.execution.filled_fiat, fiatCurrency)}</span></div>
                      {(submit.result.execution.fees ?? []).map(fee => (
                        <div key={fee.asset} className="flex justify-between gap-2"><span className="text-muted">Fee ({fee.asset})</span><span className="mono-nums">{fmtBtc(fee.amount)} {fee.asset}</span></div>
                      ))}
                      {submit.result.execution.poll_incomplete && (
                        <div className="flex justify-between gap-2"><span className="text-accent">Note</span><span className="text-accent text-[0.7rem] text-right">Fill details incomplete — order may still be settling</span></div>
                      )}
                    </>
                  )}
                </div>
              )}
            </>
          )}
          {activeTab === 'hedge' && (
            <>
              {isHedgeless && hedgeSubmit.phase === 'idle' && <span className="text-muted">Awaiting LND-funded DEX execution.</span>}
              {isHedgeless && hedgeSubmit.phase === 'submitting' && <span className="text-accent">Taking and funding the offer from the LND pool…</span>}
              {isHedgeless && hedgeSubmit.phase === 'done' && hedgeSubmit.funding && (
                <div className="flex flex-col gap-1.5 text-text">
                  <div className="flex justify-between gap-2"><span className="text-muted">Status</span><span className="text-green font-medium">{hedgeSubmit.funding.status}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">DEX</span><span className="mono-nums">{hedgeSubmit.funding.exchange}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">Method</span><span className="mono-nums">{hedgeSubmit.funding.method}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">BTC committed</span><span className="mono-nums">{fmtBtc(hedgeSubmit.funding.amount_btc)}</span></div>
                  {(hedgeSubmit.funding.txid || hedgeSubmit.funding.payment_hash) && (
                    <div className="flex justify-between gap-2"><span className="text-muted">Receipt</span><span className="mono-nums truncate max-w-40" title={hedgeSubmit.funding.txid ?? hedgeSubmit.funding.payment_hash}>{hedgeSubmit.funding.txid ?? hedgeSubmit.funding.payment_hash}</span></div>
                  )}
                </div>
              )}
              {!isHedgeless && (
                <>
              {hedgeSubmit.phase === 'idle' && submit.phase === 'idle' && <span className="text-muted">Awaiting spot trade.</span>}
              {hedgeSubmit.phase === 'idle' && submit.phase !== 'idle' && !bd?.hedge?.venue && <span className="text-muted">No hedge venue in offer breakdown.</span>}
              {hedgeSubmit.phase === 'idle' && submit.phase === 'done' && !!bd?.hedge?.venue && <span className="text-muted">Hedge not triggered.</span>}
              {hedgeSubmit.phase === 'submitting' && <span className="text-accent">Opening {bd?.hedge?.side ?? ''} on {bd?.hedge?.venue ?? ''}…</span>}
              {hedgeSubmit.phase === 'error' && hedgeSubmit.error && <ErrorText error={hedgeSubmit.error} />}
              {hedgeSubmit.phase === 'done' && hedgeSubmit.note && <span className="text-muted">{hedgeSubmit.note}</span>}
              {hedgeSubmit.phase === 'done' && hedgeSubmit.result && (
                <div className="flex flex-col gap-1.5 text-text">
                  <div className="flex justify-between gap-2"><span className="text-muted">Status</span><span className="text-green font-medium">{hedgeSubmit.result.status || 'submitted'}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">Venue</span><span className="mono-nums">{hedgeSubmit.result.venue}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">Instrument</span><span className="mono-nums">{hedgeSubmit.result.instrument}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">Side</span><span className="mono-nums">{hedgeSubmit.result.side}</span></div>
                  <div className="flex justify-between gap-2"><span className="text-muted">BTC</span><span className="mono-nums">{fmtBtc(hedgeSubmit.result.btc_notional)}</span></div>
                  {hedgeSubmit.result.order_id && (
                    <div className="flex justify-between gap-2"><span className="text-muted">Order</span><span className="mono-nums truncate max-w-40" title={hedgeSubmit.result.order_id}>{hedgeSubmit.result.order_id}</span></div>
                  )}
                </div>
              )}
              {liveHedgeVenue && (
                <LiveHedgePosition position={livePosition} socketConnected={liveSocketConnected} />
              )}
                </>
              )}
              {isHedgeless && hedgeSubmit.phase === 'error' && hedgeSubmit.error && <ErrorText error={hedgeSubmit.error} />}
            </>
          )}
          {activeTab === 'wallet' && (
            <>
              {walletSubmit.phase === 'idle' && submit.phase === 'idle' && !receivingAddress && (
                <span className="text-muted">Submit a trade to begin.</span>
              )}
              {walletSubmit.phase === 'idle' && receivingAddress && (
                <div className="flex flex-col gap-1.5 text-text">
                  <div className="flex justify-between gap-2"><span className="text-muted">Receiving address</span><span className="mono-nums truncate max-w-40" title={receivingAddress}>{receivingAddress}</span></div>
                  {submit.phase === 'idle' && <span className="text-muted text-[0.68rem]">From pre-trade whitelist check.</span>}
                </div>
              )}
              {walletSubmit.phase === 'submitting' && (
                <div className="flex flex-col gap-1.5 text-text">
                  <span className="text-accent">{isBisq ? 'Accepting the confirmed Bisq quote…' : 'Initiating CEX withdrawal to LND wallet…'}</span>
                  {receivingAddress && (
                    <div className="flex justify-between gap-2"><span className="text-muted">Receiving address</span><span className="mono-nums truncate max-w-40" title={receivingAddress}>{receivingAddress}</span></div>
                  )}
                </div>
              )}
              {walletSubmit.phase === 'error' && walletSubmit.error && <ErrorText error={walletSubmit.error} />}
              {walletSubmit.phase === 'done' && walletSubmit.accepted && !walletSubmit.result && (
                <div className="flex flex-col gap-1.5 text-text">
                  <div className="flex justify-between gap-2">
                    <span className="text-muted">Status</span>
                    <span className="text-green font-medium">{cexStatusLabel(walletSubmit.txStatus ?? 'accepted')}</span>
                  </div>
                  {walletSubmit.transactionId != null && walletSubmit.transactionId > 0 && (
                    <div className="flex justify-between gap-2">
                      <span className="text-muted">Transaction</span>
                      <span className="mono-nums">#{walletSubmit.transactionId}</span>
                    </div>
                  )}
                  <span className="text-muted text-[0.68rem]">Closing this page does not cancel the accepted trade.</span>
                </div>
              )}
              {walletSubmit.phase === 'done' && walletSubmit.result && (
                <div className="flex flex-col gap-1.5 text-text">
                  <div className="flex justify-between gap-2">
                    <span className="text-muted">Status</span>
                    <span className="text-green font-medium">{cexStatusLabel(withdrawalTrack?.cex_status ?? walletSubmit.result.cex_status ?? 'submitted')}</span>
                  </div>
                  <div className="flex justify-between gap-2"><span className="text-muted">Amount</span><span className="mono-nums">{fmtBtc(walletSubmit.result.amount_btc)} BTC</span></div>
                  {walletSubmit.result.withdrawal_id && (
                    <div className="flex justify-between gap-2"><span className="text-muted">Withdrawal</span><span className="mono-nums truncate max-w-40" title={walletSubmit.result.withdrawal_id}>{walletSubmit.result.withdrawal_id}</span></div>
                  )}
                  {walletSubmit.transactionId != null && walletSubmit.transactionId > 0 && (
                    <div className="flex justify-between gap-2">
                      <span className="text-muted">Transaction</span>
                      <span className="mono-nums">#{walletSubmit.transactionId}</span>
                    </div>
                  )}
                  {walletSubmit.transactionId != null && walletSubmit.transactionId > 0 && (
                    <div className="flex justify-between gap-2">
                      <span className="text-muted">{isHedgeless ? 'Pool target' : 'DEX relay'}</span>
                      <span className="text-muted text-[0.68rem]">{isHedgeless && walletSubmit.poolRefill ? `${fmtBtc(walletSubmit.poolRefill.target_btc)} BTC · ${cexStatusLabel(walletSubmit.poolRefill.status)}` : 'Pending ≥1 conf, then auto-relay'}</span>
                    </div>
                  )}
                  {receivingAddress && (
                    <div className="flex justify-between gap-2"><span className="text-muted">LND address</span><span className="mono-nums truncate max-w-40" title={receivingAddress}>{receivingAddress}</span></div>
                  )}
                </div>
              )}
              {walletTrackActive && (
                <LiveWithdrawalStatus track={withdrawalTrack} loading={withdrawalTrackLoading} error={withdrawalTrackError} />
              )}
            </>
          )}
        </div>
      </div>

      {/* Confirmation dialog */}
      {confirmOpen && (
        <div
          className="fixed inset-0 z-50 flex items-end sm:items-center justify-center bg-black/60 p-0 sm:p-4"
          role="button"
          tabIndex={0}
          aria-label="Close confirmation dialog"
          onClick={event => {
            if (event.target === event.currentTarget) closeConfirm();
          }}
          onKeyDown={event => {
            if (event.key === 'Enter' || event.key === ' ') {
              event.preventDefault();
              closeConfirm();
            }
          }}
        >
          <div
            className="bg-surface border border-border sm:rounded-xl rounded-t-xl p-3 sm:p-4 w-full max-w-2xl max-h-[100dvh] sm:max-h-[min(100dvh-2rem,52rem)] flex flex-col gap-2.5 sm:gap-3 shadow-xl shadow-black/40"
            role="dialog"
            aria-modal="true"
            aria-labelledby="trade-confirm-title"
          >
            <div className="shrink-0 flex flex-col gap-1.5">
              <h3 id="trade-confirm-title" className="text-[0.85rem] font-semibold text-text tracking-tight">
                {isRobosats && !isAsk
                  ? (isHedgeless ? 'Confirm RoboSats sale' : 'Confirm BTC sale on RoboSats')
                  : (isHedgeless ? 'Confirm hedgeless trade' : 'Confirm market buy')}
              </h3>
              <p className="text-[0.72rem] text-muted leading-relaxed">
                {isRobosats && !isAsk
                  ? (isHedgeless
                    ? <>This sells BTC on RoboSats from LND immediately. A replacement market <span className="text-green font-medium">BUY</span> and withdrawal will follow automatically.</>
                    : <>This sells BTC on RoboSats after a real market <span className="text-green font-medium">BUY</span> and withdrawal. Funds will be spent immediately.</>)
                  : (isHedgeless
                    ? <>This takes the DEX offer and spends BTC from LND immediately. A replacement market <span className="text-green font-medium">BUY</span> and withdrawal will follow automatically.</>
                    : <>This places a real market <span className="text-green font-medium">BUY</span> order. Funds will be spent immediately.</>)}
              </p>
            </div>

            <div className="shrink-0 rounded-lg border border-border bg-bg px-3 py-2 grid grid-cols-2 sm:grid-cols-4 gap-x-3 gap-y-1.5 text-[0.74rem]">
              <div className="flex flex-col gap-0.5 min-w-0">
                <span className="text-[0.58rem] uppercase tracking-wide text-muted">CEX</span>
                <span className="text-text font-medium truncate">{quote?.resolved_route?.provider ?? cexLabel}</span>
              </div>
              <div className="flex flex-col gap-0.5 min-w-0">
                <span className="text-[0.58rem] uppercase tracking-wide text-muted">Amount</span>
                <span className="text-text mono-nums truncate">{fmtBtc(isBisq && bisqQuote.quote ? bisqQuote.quote.trade_amount_sats / 100_000_000 : confirmBtc)} BTC</span>
              </div>
              <div className="flex flex-col gap-0.5 min-w-0">
                <span className="text-[0.58rem] uppercase tracking-wide text-muted">{isBisq ? 'Bisq fiat' : requiresQuote ? 'Fiat proceeds' : 'Est. cost'}</span>
                <span className="text-text mono-nums truncate">{isBisq && bisqQuote.quote ? fmtFiat(bisqQuote.quote.fiat_amount, fiatCurrency) : confirmFiat != null ? fmtFiat(confirmFiat, fiatCurrency) : '—'}</span>
              </div>
              <div className="flex flex-col gap-0.5 min-w-0">
                <span className="text-[0.58rem] uppercase tracking-wide text-muted">Payment</span>
                <span className="text-text font-medium truncate">{resolvedPaymentMethod || (checks.phase === 'done' ? checks.report?.resolved_payment_method : undefined) || '—'}</span>
              </div>
            </div>

            {isBisq && bisqQuote.phase === 'loading' && (
              <p className="shrink-0 text-[0.68rem] text-muted">Requesting the live Bisq funding quote…</p>
            )}
            {isBisq && bisqQuote.phase === 'error' && (
              <div className="shrink-0 rounded-lg border border-red/35 bg-red/10 px-3 py-2 text-[0.7rem] leading-snug">{bisqQuote.error && <ErrorText error={bisqQuote.error} />}</div>
            )}
            {isBisq && bisqQuote.quote && (
              <div className="shrink-0 rounded-lg border border-border bg-bg px-3 py-2 grid grid-cols-2 sm:grid-cols-4 gap-x-3 gap-y-1.5 text-[0.7rem]">
                <div className="flex flex-col gap-0.5"><span className="text-[0.58rem] uppercase tracking-wide text-muted">Deposit</span><span className="mono-nums">{fmtBtc(bisqQuote.quote.security_deposit_sats / 100_000_000)} BTC</span></div>
                <div className="flex flex-col gap-0.5"><span className="text-[0.58rem] uppercase tracking-wide text-muted">Bisq fees</span><span className="mono-nums">{fmtBtc((bisqQuote.quote.taker_fee_sats + bisqQuote.quote.mining_fee_sats) / 100_000_000)} BTC</span></div>
                <div className="flex flex-col gap-0.5"><span className="text-[0.58rem] uppercase tracking-wide text-muted">Wallet debit</span><span className="mono-nums">{fmtBtc(bisqQuote.quote.total_to_pay_sats / 100_000_000)} BTC</span></div>
                <div className="flex flex-col gap-0.5 min-w-0"><span className="text-[0.58rem] uppercase tracking-wide text-muted">Funding address</span><span className="mono-nums truncate" title={bisqQuote.quote.funding_address}>{bisqQuote.quote.funding_address}</span></div>
                <div>Maximum CEX spend: {fmtFiat(bisqQuote.quote.limits.max_cex_fiat_spend ?? 0, fiatCurrency)}</div>
                <div>Maximum wallet debit: {fmtBtc((bisqQuote.quote.limits.max_wallet_debit_sats ?? 0) / 100_000_000)} BTC</div>
                <div>Minimum fiat proceeds: {fmtFiat(bisqQuote.quote.limits.min_fiat_proceeds ?? 0, fiatCurrency)}</div>
                <div>Quote expires: {new Date(bisqQuote.quote.expires_at).toLocaleTimeString()}</div>
              </div>
            )}

            {requiresQuote && (offer.payment_methods?.length ?? 0) > 1 && !offer.payment_methods?.includes(filters.payment ?? '') && (
              <label className="shrink-0 text-xs text-muted">
                Payment method
                <select className="ml-2 bg-bg text-text border border-border rounded px-2 py-1" value={resolvedPaymentMethod} onChange={event => setChosenMethod(event.target.value)}>
                  <option value="">Choose a method</option>
                  {offer.payment_methods?.map(method => <option key={method} value={method}>{method}</option>)}
                </select>
              </label>
            )}
            {!requiresQuote && !resolvedPaymentMethod && (offer.payment_methods?.length ?? 0) > 1 && (
              <p className="shrink-0 text-[0.68rem] text-muted">
                This offer accepts multiple payment methods — the highest-priority linked method from the Payments tab is used automatically.
              </p>
            )}
            {quote && (
              <p className="shrink-0 text-[0.68rem] text-muted">
                {quote.resolved_route && <>Net premium {quote.resolved_route.net_premium_percent.toFixed(2)}% · Capital {fmtFiat(quote.resolved_route.required_capital, quote.resolved_route.fiat_currency)} · </>}
                Spending caps: bond {quote.max_bond_sat.toLocaleString('de-DE')} sat · escrow {quote.max_escrow_sat.toLocaleString('de-DE')} sat.
                {quoteLoading ? ' Refreshing quote…' : quoteFresh ? '' : ' Quote expired.'}
              </p>
            )}
            {wantsQuote && !quoteLoading && !quoteFresh && (
              <button type="button" className="text-xs text-accent" onClick={() => setQuoteAttempt(n => n + 1)}>Refresh quote</button>
            )}
            {quoteError && (
              <ErrorText error={quoteError} className="shrink-0 text-[0.68rem]" />
            )}

            <div className="min-h-0 flex-1 overflow-hidden flex flex-col">
              <PreTradeChecksPanel
                phase={checks.phase}
                report={checks.report}
                error={checks.error}
                isHedgeless={isHedgeless}
                isLightningRoute={isLightningRoute}
              />
            </div>

            {checks.phase === 'done' && checks.report && !checks.report.ok && (
              <div className="shrink-0 rounded-lg border border-red/35 bg-red/10 px-3 py-2 text-[0.7rem] text-red leading-snug">
                Resolve the failed check(s) above before trading.
              </div>
            )}

            <div className="shrink-0 flex items-center justify-end gap-2 pt-0.5 border-t border-border/60 sm:border-0">
              <button type="button" onClick={closeConfirm} className="text-[0.72rem] px-3 py-1.5 rounded-md border border-border text-muted hover:border-muted/60 hover:text-text transition-colors">Cancel</button>
              <button
                type="button"
                onClick={runTrade}
                disabled={!canConfirm}
                title={canConfirm ? undefined : (requiresQuote && !quoteFresh ? 'A current execution quote is required' : isBisq && bisqQuote.phase !== 'done' ? 'Waiting for the live Bisq quote' : 'All pre-trade checks must pass first')}
                className={`text-[0.72rem] px-3 py-1.5 rounded-md border font-semibold transition-colors ${canConfirm ? 'border-green/50 bg-green/15 text-green hover:bg-green/25' : 'border-border bg-surface text-muted cursor-not-allowed'}`}
              >
                {checks.phase === 'running' || (requiresQuote && quoteLoading) ? 'Checking…' : isBisq && bisqQuote.phase === 'loading' ? 'Quoting…' : (isRobosats && !isAsk) ? (isHedgeless ? 'Sell and refill' : 'Sell BTC on RoboSats') : (isHedgeless ? 'Take and refill' : 'Confirm buy')}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

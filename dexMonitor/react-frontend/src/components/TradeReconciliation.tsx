import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { useAction } from '../shared/queryClient';
import { errorMessage } from '../api/client';
import { fetchTransactionRecovery, recordTransactionSettlement, resolveTransactionReview } from '../utils/api';
import type { components } from '../generated/monitor-api';

type Statement = components['schemas']['SettlementInput'];
type Receipt = components['schemas']['TradeSettlement'];
type Decision = components['schemas']['ResolveReviewRequest'];
type Resolution = components['schemas']['ResolveReviewResult'];

const amounts = [
  ['fiat_credit_eur_cents', 'Bank credit', 1],
  ['spot_debit_eur_cents', 'Spot debit including commission', -1],
  ['hedge_net_eur_cents', 'Hedge P&L after fees and funding', 1],
  ['inventory_net_eur_cents', 'Realized inventory adjustment', 1],
  ['other_fees_eur_cents', 'Other fees paid separately', -1],
] as const;

const button = 'rounded border border-accent/50 px-2 py-1 text-accent disabled:opacity-50';
const field = 'rounded border border-border bg-surface px-2 py-1 text-text min-w-0';

export function RecoveryCheck({ id }: { id: number }) {
  const { data: report, error, isFetching: busy, refetch } = useQuery({
    queryKey: ['transaction-recovery', id],
    queryFn: () => fetchTransactionRecovery(id),
    enabled: false,
  });
  const lines = error ? [errorMessage(error)] : report ? [report.status, ...report.observations] : [];
  return <section className="my-2 text-[0.72rem]">
    <button type="button" className={button} disabled={busy} onClick={() => void refetch()}>
      {busy ? 'Checking receipts…' : 'Inspect recovery evidence'}
    </button>
    <ul className="mt-1 break-words text-text" aria-live="polite">
      {lines.map((line, i) => <li key={i}>{line}</li>)}
    </ul>
  </section>;
}

/** Lets the operator restart a parked release or pool refill, or close a trade settled by hand. */
export function ResolveReview({ id, dex, cex, canResume, canRetryRefill, canClose, onResolved }: {
  id: number;
  dex: string;
  cex: string;
  canResume: boolean;
  canRetryRefill: boolean;
  canClose: boolean;
  onResolved: (result: Resolution) => void;
}) {
  const { run, busy, error } = useAction();
  function submit(form: HTMLFormElement, action: Decision['action']) {
    const data = new FormData(form);
    const decision: Decision = { action, confirmed: data.has('confirmed') };
    if (action === 'close') decision.note = String(data.get('note')).trim();
    run(async () => onResolved(await resolveTransactionReview(id, decision)));
  }
  return <details className="my-2 text-[0.72rem]">
    <summary className="cursor-pointer text-accent">{canClose ? 'Resolve parked trade' : 'Resolve parked refill'}</summary>
    {canResume && <form className="mt-2 grid max-w-lg gap-2" onSubmit={event => { event.preventDefault(); submit(event.currentTarget, 'resume_release'); }}>
      <p>The buyer has paid, but the BTC release stopped. This hands the trade back to the release worker.</p>
      <label><input required name="confirmed" type="checkbox" /> I checked the trade on {dex}: there is no dispute, and the BTC should go to the buyer.</label>
      <button className={button} disabled={busy}>Resume release for #{id}</button>
    </form>}
    {canRetryRefill && <form className="mt-2 grid max-w-lg gap-2" onSubmit={event => { event.preventDefault(); submit(event.currentTarget, 'retry_refill'); }}>
      <p>The BTC that this trade took from the pool was not bought back. This hands the purchase back to the refill worker, within the price you approved.</p>
      <label><input required name="confirmed" type="checkbox" /> The order history on {cex} shows no purchase for this trade, or a complete one that was not withdrawn. I did not buy the BTC myself.</label>
      <button className={button} disabled={busy}>Retry refill for #{id}</button>
    </form>}
    {canClose && <form className="mt-3 grid max-w-lg gap-2" onSubmit={event => { event.preventDefault(); submit(event.currentTarget, 'close'); }}>
      <p>Close the trade only after you settled it by hand. The bot stops watching it. New trades stay blocked until you record the settlement statement.</p>
      <label className="grid grid-cols-2 items-center gap-2">How was it settled?
        <input className={field} required name="note" maxLength={500} />
      </label>
      <label><input required name="confirmed" type="checkbox" /> No BTC, fiat, bond, order or withdrawal of this trade is still open on the DEX, the exchange or in the wallet.</label>
      <button className={button} disabled={busy}>Close trade #{id}</button>
    </form>}
    {error && <span role="alert" className="text-red">{errorMessage(error)}</span>}
  </details>;
}

export function RecordSettlement({ id, onSaved }: { id: number; onSaved: (receipt: Receipt) => void }) {
  const { run, busy, error } = useAction();
  const [values, setValues] = useState<Record<string, string>>({});
  const complete = amounts.every(([key]) => values[key]?.trim() && Number.isSafeInteger(Number(values[key])));
  const net = amounts.reduce((sum, [key, , sign]) => sum + sign * Number(values[key]), 0);
  function submit(form: HTMLFormElement) {
    if (!complete) return;
    const data = new FormData(form);
    const input: Statement = {
      reference: String(data.get('reference')).trim(),
      fiat_credit_eur_cents: Number(values.fiat_credit_eur_cents),
      spot_debit_eur_cents: Number(values.spot_debit_eur_cents),
      hedge_net_eur_cents: Number(values.hedge_net_eur_cents),
      inventory_net_eur_cents: Number(values.inventory_net_eur_cents),
      other_fees_eur_cents: Number(values.other_fees_eur_cents),
      all_balances_reconciled: data.has('reconciled'),
    };
    run(async () => onSaved(await recordTransactionSettlement(id, input)));
  }
  return <details className="my-2 text-[0.72rem]">
    <summary className="cursor-pointer text-accent">Record realized P&amp;L</summary>
    <form className="mt-2 grid max-w-lg gap-2" onSubmit={event => { event.preventDefault(); submit(event.currentTarget); }}>
      <p>Use settled statement amounts in EUR cents. Enter zero explicitly. Count each fee once. Leave the trade unreconciled while funds or collateral are outstanding.</p>
      {amounts.map(([key, label]) => <label key={key} className="grid grid-cols-2 items-center gap-2">
        {label}
        <input required type="number" step="1" min={key.includes('_net_') ? -1e14 : 0} max={1e14} className={field}
          value={values[key] ?? ''} onChange={event => setValues({ ...values, [key]: event.target.value })} />
      </label>)}
      <label className="grid grid-cols-2 items-center gap-2">Unique statement reference
        <input className={field} required name="reference" minLength={6} maxLength={256} />
      </label>
      <output>{complete ? `Realized P&L €${(net / 100).toFixed(2)}` : 'Enter all five amounts'}</output>
      <label><input required name="reconciled" type="checkbox" /> I verified the bank, exchange, hedge, fees, FX and wallet balances. This entry is final.</label>
      <button className={button} disabled={busy || !complete}>Record settlement for #{id}</button>
      {error && <span role="alert" className="text-red">{errorMessage(error)}</span>}
    </form>
  </details>;
}

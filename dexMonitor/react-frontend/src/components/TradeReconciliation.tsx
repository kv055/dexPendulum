import { useState } from 'react';
import { apiFetch, apiPost, errorMessage } from '../api/client';
import type { components } from '../generated/monitor-api';

type Statement = components['schemas']['SettlementInput'];
type Receipt = components['schemas']['TradeSettlement'];
type Inspection = components['schemas']['TradeRecovery'];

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
  const [lines, setLines] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  async function inspect() {
    setBusy(true);
    try {
      const report = await apiFetch<Inspection>(`/api/taker-controller/transactions/${id}/recovery`);
      setLines([report.status, ...report.observations]);
    } catch (error) {
      setLines([errorMessage(error)]);
    } finally {
      setBusy(false);
    }
  }
  return <section className="my-2 text-[0.72rem]">
    <button type="button" className={button} disabled={busy} onClick={() => void inspect()}>
      {busy ? 'Checking receipts…' : 'Inspect recovery evidence'}
    </button>
    <ul className="mt-1 break-words text-text" aria-live="polite">
      {lines.map((line, i) => <li key={i}>{line}</li>)}
    </ul>
  </section>;
}

export function RecordSettlement({ id, onSaved }: { id: number; onSaved: (receipt: Receipt) => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [values, setValues] = useState<Record<string, string>>({});
  const complete = amounts.every(([key]) => values[key]?.trim() && Number.isSafeInteger(Number(values[key])));
  const net = amounts.reduce((sum, [key, , sign]) => sum + sign * Number(values[key]), 0);
  async function submit(form: HTMLFormElement) {
    if (busy || !complete) return;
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
    setBusy(true);
    setError('');
    try {
      const receipt = await apiPost<Receipt>(`/api/taker-controller/transactions/${id}/settlement`, input);
      onSaved(receipt);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }
  return <details className="my-2 text-[0.72rem]">
    <summary className="cursor-pointer text-accent">Record realized P&amp;L</summary>
    <form className="mt-2 grid max-w-lg gap-2" onSubmit={event => { event.preventDefault(); void submit(event.currentTarget); }}>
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
      {error && <span role="alert" className="text-red">{error}</span>}
    </form>
  </details>;
}

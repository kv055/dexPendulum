import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { errorMessage } from '../../api/client';
import { useAction, useLatest } from '../../shared/queryClient';
import {
  fetchBisqWalletAddresses,
  fetchBisqWalletBalances,
  fetchBisqWalletTransactions,
  fetchBisqFundingDestination,
  setBisqFundingDestination,
  withdrawBisqWallet,
} from '../../utils/api';
import type {
  BisqWalletAddress,
  BisqWalletBalances,
  BisqWalletTransaction,
} from '../../types';
import { CollapsibleSection, SectionState } from './AccountDetailPrimitives';

const inputCls =
  'w-full rounded-md border border-border bg-bg px-2 py-1.5 text-xs text-text outline-none focus:border-accent';
const labelCls = 'text-[0.65rem] text-muted';
const buttonCls =
  'rounded-md border border-border bg-bg px-2 py-1 text-xs font-medium text-text transition hover:bg-surface disabled:cursor-not-allowed disabled:opacity-50';
const primaryButtonCls =
  'rounded-md border border-accent bg-accent/10 px-2 py-1 text-xs font-medium text-accent transition hover:bg-accent/20 disabled:cursor-not-allowed disabled:opacity-50';
const dangerButtonCls =
  'rounded-md border border-red bg-red/10 px-2 py-1 text-xs font-medium text-red transition hover:bg-red/20 disabled:cursor-not-allowed disabled:opacity-50';

function formatSats(sats: number): string {
  const btc = sats / 100_000_000;
  return `${btc.toFixed(8)} BTC`;
}

function shortenTxID(txID: string): string {
  if (txID.length <= 16) return txID;
  return `${txID.slice(0, 8)}…${txID.slice(-6)}`;
}

function CopyButton({ value, title }: { value: string; title: string }) {
  return (
    <button
      type="button"
      className="rounded-md border border-transparent px-1 text-muted transition hover:border-border hover:text-text"
      title={title}
      aria-label={title}
      onClick={() => void navigator.clipboard?.writeText(value)}
    >
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className="h-3 w-3" aria-hidden="true">
        <rect x="9" y="9" width="11" height="11" rx="2" />
        <path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1" />
      </svg>
    </button>
  );
}

const WALLET_KEY = ['bisq-wallet'];

interface WalletData {
  balances: BisqWalletBalances | null;
  addresses: BisqWalletAddress[];
  transactions: BisqWalletTransaction[];
  /** Undefined when the funding destination could not be read, so the shown one is kept. */
  designated?: string | null;
  error: string | null;
}

// Loads the four wallet views. A failed view keeps its empty value, and the
// first failure becomes the error.
async function fetchWalletData(): Promise<WalletData> {
  const [balances, addresses, transactions, destination] = await Promise.allSettled([
    fetchBisqWalletBalances(),
    fetchBisqWalletAddresses(),
    fetchBisqWalletTransactions(),
    fetchBisqFundingDestination(),
  ] as const);
  const failed = [balances, addresses, transactions].find(view => view.status === 'rejected');
  return {
    balances: balances.status === 'fulfilled' ? balances.value : null,
    addresses: addresses.status === 'fulfilled' ? addresses.value.addresses : [],
    transactions: transactions.status === 'fulfilled' ? transactions.value.transactions : [],
    designated: destination.status === 'fulfilled' ? destination.value.destination?.address ?? null : undefined,
    error: failed ? errorMessage(failed.reason) : null,
  };
}

const NO_DATA: WalletData = { balances: null, addresses: [], transactions: [], error: null };

function BisqWalletPanel() {
  const queryClient = useQueryClient();
  const { data = NO_DATA, isFetching: loading, refetch } = useQuery({ queryKey: WALLET_KEY, queryFn: fetchWalletData });
  const designated = useLatest(data.designated);
  const designate = useAction();
  const error = loading ? null : (designate.error && errorMessage(designate.error)) ?? data.error;
  const load = () => {
    designate.reset();
    void refetch();
  };

  // Withdrawal form state: edit → review → done.
  const [step, setStep] = useState<'edit' | 'review' | 'done'>('edit');
  const [address, setAddress] = useState('');
  const [amount, setAmount] = useState('');
  const [feeRate, setFeeRate] = useState('');
  const [memo, setMemo] = useState('');
  const withdrawal = useAction();
  const submitting = withdrawal.busy;
  const withdrawError = withdrawal.error && errorMessage(withdrawal.error);
  const [sentTx, setSentTx] = useState<BisqWalletTransaction | null>(null);

  const amountValid = /^\d*(\.\d{1,8})?$/.test(amount.trim()) && Number(amount) > 0;
  const addressValid = address.trim().length >= 20;
  const canReview = addressValid && amountValid && /^[1-9]\d*$/.test(feeRate.trim());

  const submitWithdrawal = () => withdrawal.run(async () => {
    const response = await withdrawBisqWallet({
      address: address.trim(),
      amount_btc: amount.trim(),
      tx_fee_rate: feeRate.trim(),
      memo: memo.trim() || undefined,
    });
    setSentTx(response.transaction);
    setStep('done');
    void refetch();
  });

  const resetForm = () => {
    setStep('edit');
    setAddress('');
    setAmount('');
    setFeeRate('');
    setMemo('');
    withdrawal.reset();
    setSentTx(null);
  };

  return (
    <div className="grid gap-2">
      <div className="flex items-center justify-between">
        <span className="text-[0.65rem] uppercase tracking-wider text-muted">Balances</span>
        <button type="button" className={buttonCls} onClick={load} disabled={loading}>
          Refresh
        </button>
      </div>
      <SectionState loading={loading} error={error} emptyMessage="No wallet data." hasData={!!(data.balances?.btc || data.balances?.bsq || data.addresses.length)} onRetry={load} />
      {data.balances?.btc ? (
        <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
          {[
            ['Available', formatSats(data.balances.btc.available_sats)],
            ['Reserved (offers)', formatSats(data.balances.btc.reserved_sats)],
            ['Locked (trades)', formatSats(data.balances.btc.locked_sats)],
            ['Total', formatSats(data.balances.btc.total_available_sats)],
          ].map(([label, value]) => (
            <div key={label} className="rounded-lg border border-border bg-bg px-2.5 py-2">
              <div className="text-[0.6rem] font-medium uppercase tracking-wider text-muted">{label}</div>
              <div className="mt-1 break-all font-mono text-xs font-semibold text-text">{value}</div>
            </div>
          ))}
        </div>
      ) : null}
      {data.balances?.bsq ? (
        <p className="text-[0.65rem] text-muted">
          BSQ: {(data.balances.bsq.available_confirmed_sats / 100_000_000).toFixed(4)} available ·{' '}
          {(data.balances.bsq.locked_for_voting_sats / 100_000_000).toFixed(4)} voting ·{' '}
          {(data.balances.bsq.unlocking_bonds_sats / 100_000_000).toFixed(4)} unlocking
        </p>
      ) : null}

      {/* --- Addresses --- */}
      <span className="mt-1 text-[0.65rem] uppercase tracking-wider text-muted">Funding addresses</span>
      <div className="grid gap-1">
        {data.addresses.map(a => (
          <div key={a.address} className="flex items-center justify-between gap-2 rounded-lg border border-border bg-bg px-2 py-1.5">
            <span className="min-w-0 truncate font-mono text-xs text-text">{a.address}</span>
            <span className="flex shrink-0 items-center gap-2">
              {designated === a.address ? (
                <span className="rounded-full border border-green/40 px-1.5 py-0 text-[0.6rem] text-green">designated</span>
              ) : (
                <button
                  type="button"
                  className={buttonCls}
                  disabled={designate.busyKey === a.address}
                  onClick={() => designate.run(async () => {
                    await setBisqFundingDestination(a.address);
                    queryClient.setQueryData<WalletData>(WALLET_KEY, prev => prev && { ...prev, designated: a.address });
                  }, a.address)}
                >
                  {designate.busyKey === a.address ? 'Saving…' : 'Use for CEX funding'}
                </button>
              )}
              {!a.is_address_unused ? (
                a.balance_sats > 0 ? (
                  <span className="font-mono text-[0.65rem] text-text">{formatSats(a.balance_sats)}</span>
                ) : (
                  <span className="text-[0.65rem] text-muted">{a.num_confirmations} conf</span>
                )
              ) : (
                <span className="rounded-full border border-border px-1.5 py-0 text-[0.6rem] text-muted">unused</span>
              )}
              <CopyButton value={a.address} title="Copy address" />
            </span>
          </div>
        ))}
      </div>

      {/* --- Withdrawal --- */}
      <span className="mt-1 text-[0.65rem] uppercase tracking-wider text-muted">Withdraw</span>
      {step === 'edit' ? (
        <div className="grid gap-2 rounded-lg border border-border bg-bg p-2">
          <label className={`grid gap-1 ${labelCls}`}>
            Destination BTC address
            <input className={inputCls} value={address} onChange={e => setAddress(e.target.value)} placeholder="bc1…" spellCheck={false} />
          </label>
          <div className="grid grid-cols-2 gap-2">
            <label className={`grid gap-1 ${labelCls}`}>
              Amount (BTC)
              <input className={inputCls} value={amount} onChange={e => setAmount(e.target.value)} placeholder="0.00500000" inputMode="decimal" />
            </label>
            <label className={`grid gap-1 ${labelCls}`}>
              Fee rate (whole sats/vbyte, required)
              <input className={inputCls} value={feeRate} onChange={e => setFeeRate(e.target.value)} placeholder="sats/vbyte" inputMode="numeric" />
            </label>
          </div>
          <label className={`grid gap-1 ${labelCls}`}>
            Memo (optional)
            <input className={inputCls} value={memo} onChange={e => setMemo(e.target.value)} maxLength={512} />
          </label>
          {withdrawError ? <span className="break-words text-xs text-red">{withdrawError}</span> : null}
          <div className="flex justify-end">
            <button type="button" className={primaryButtonCls} disabled={!canReview} onClick={() => setStep('review')}>
              Review withdrawal
            </button>
          </div>
        </div>
      ) : step === 'review' ? (
        <div className="grid gap-2 rounded-lg border border-border bg-bg p-2">
          <p className="text-xs text-text">Send <span className="font-mono font-semibold">{amount.trim()} BTC</span> to</p>
          <p className="break-all font-mono text-xs text-text">{address.trim()}</p>
          <p className={labelCls}>Fee rate {feeRate.trim()} sats/vbyte</p>
          {memo.trim() ? <p className={labelCls}>Memo: {memo.trim()}</p> : null}
          <p className="text-[0.65rem] text-red">On-chain Bitcoin transfers cannot be reversed.</p>
          {withdrawError ? <span className="break-words text-xs text-red">{withdrawError}</span> : null}
          <div className="flex justify-end gap-2">
            <button type="button" className={buttonCls} onClick={resetForm} disabled={submitting}>
              Cancel
            </button>
            <button type="button" className={dangerButtonCls} onClick={submitWithdrawal} disabled={submitting}>
              {submitting ? 'Sending…' : 'Send now'}
            </button>
          </div>
        </div>
      ) : (
        <div className="grid gap-2 rounded-lg border border-green/40 bg-green/5 p-2">
          <p className="text-xs text-text">Withdrawal broadcast.</p>
          {sentTx ? (
            <span className="flex min-w-0 items-center gap-1">
              <span className="min-w-0 break-all font-mono text-xs text-text">{sentTx.tx_id}</span>
              <CopyButton value={sentTx.tx_id} title="Copy transaction id" />
            </span>
          ) : null}
          <button type="button" className={`${buttonCls} justify-self-start`} onClick={resetForm}>
            New withdrawal
          </button>
        </div>
      )}

      {/* --- Transaction history --- */}
      <div className="mt-1 flex items-center justify-between">
        <span className="text-[0.65rem] uppercase tracking-wider text-muted">Transaction history</span>
        <span className="text-[0.65rem] text-muted">{data.transactions.length} txs</span>
      </div>
      <div className="overflow-hidden rounded-lg border border-border bg-bg">
        {data.transactions.map((tx, index) => (
          <div key={tx.tx_id || index} className="flex items-center justify-between gap-2 border-b border-border/40 px-2 py-1.5 last:border-b-0">
            <span className="flex min-w-0 items-center gap-1">
              <span className="truncate font-mono text-xs text-text" title={tx.tx_id}>{shortenTxID(tx.tx_id)}</span>
              <CopyButton value={tx.tx_id} title="Copy transaction id" />
            </span>
            <span className="flex shrink-0 items-center gap-3 text-right text-[0.65rem]">
              <span className={`rounded-full px-1.5 py-0 ${tx.is_pending ? 'bg-yellow/15 text-yellow' : 'bg-green/15 text-green'}`}>
                {tx.is_pending ? 'pending' : 'confirmed'}
              </span>
              <span className="hidden font-mono sm:inline">{formatSats(tx.output_sum_sats)}</span>
              <span className="font-mono text-muted">{tx.fee_sats} sat fee</span>
            </span>
          </div>
        ))}
      </div>
    </div>
  );
}

// BisqWalletSection is the bisq1 wallet management entry in the account detail's
// Wallet tab: balances, funding addresses, transaction history and withdrawals.
export function BisqWalletSection() {
  const [open, setOpen] = useState(false);
  return (
    <CollapsibleSection title="Daemon wallet" summary="Balance, addresses, withdrawals" open={open} onToggle={() => setOpen(o => !o)}>
      {open ? <BisqWalletPanel /> : null}
    </CollapsibleSection>
  );
}

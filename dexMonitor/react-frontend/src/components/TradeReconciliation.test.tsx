import { cleanup, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { render } from '../test/render';
import { afterEach, expect, it, vi } from 'vitest';
import { fetchTransactionRecovery, recordTransactionSettlement, resolveTransactionReview } from '../utils/api';
import { RecordSettlement, RecoveryCheck, ResolveReview } from './TradeReconciliation';

vi.mock('../utils/api', () => ({
  fetchTransactionRecovery: vi.fn(),
  recordTransactionSettlement: vi.fn(),
  resolveTransactionReview: vi.fn(),
}));

type Resolution = Awaited<ReturnType<typeof resolveTransactionReview>>;
type Receipt = Awaited<ReturnType<typeof recordTransactionSettlement>>;

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it('inspects evidence without sending a financial action', async () => {
  vi.mocked(fetchTransactionRecovery).mockResolvedValue({ transaction_id: 4, status: 'TransactionNeedsReview', observations: ['Withdrawal unverified'] });
  render(<RecoveryCheck id={4} />);
  await userEvent.click(screen.getByText('Inspect recovery evidence'));
  expect(await screen.findByText('Withdrawal unverified')).toBeTruthy();
  expect(fetchTransactionRecovery).toHaveBeenCalledWith(4);
  expect(resolveTransactionReview).not.toHaveBeenCalled();
  expect(recordTransactionSettlement).not.toHaveBeenCalled();
});

it('requires explicit amounts and attestation before recording a net loss', async () => {
  const saved = vi.fn();
  const user = userEvent.setup();
  vi.mocked(recordTransactionSettlement).mockResolvedValue({ net_eur_cents: -75 } as Receipt);
  render(<RecordSettlement id={9} onSaved={saved} />);
  await user.click(screen.getByText('Record realized P&L'));
  const fields = screen.getAllByRole('spinbutton');
  for (const [i, value] of ['5000', '5050', '-25', '0', '0'].entries()) await user.type(fields[i], value);
  expect(screen.getByText('Realized P&L €-0.75')).toBeTruthy();
  await user.type(screen.getByRole('textbox'), 'ledger-123');
  await user.click(screen.getByRole('button'));
  expect(recordTransactionSettlement).not.toHaveBeenCalled();
  await user.click(screen.getByRole('checkbox'));
  await user.click(screen.getByRole('button'));
  expect(recordTransactionSettlement).toHaveBeenCalledWith(9, expect.objectContaining({
    hedge_net_eur_cents: -25, other_fees_eur_cents: 0, all_balances_reconciled: true,
  }));
  expect(saved).toHaveBeenCalledWith({ net_eur_cents: -75 });
});

it('resumes a parked release only after the operator confirms the venue check', async () => {
  const resolved = vi.fn();
  const user = userEvent.setup();
  vi.mocked(resolveTransactionReview).mockResolvedValue({ status: 'DexFiatHasArrived' } as Resolution);
  render(<ResolveReview id={7} dex="bisq" cex="kraken" canResume canRetryRefill={false} canClose onResolved={resolved} />);
  await user.click(screen.getByText('Resolve parked trade'));
  await user.click(screen.getByRole('button', { name: 'Resume release for #7' }));
  expect(resolveTransactionReview).not.toHaveBeenCalled();
  await user.click(screen.getByRole('checkbox', { name: /I checked the trade on bisq/ }));
  await user.click(screen.getByRole('button', { name: 'Resume release for #7' }));
  expect(resolveTransactionReview).toHaveBeenCalledWith(7, { action: 'resume_release', confirmed: true });
  expect(resolved).toHaveBeenCalledWith({ status: 'DexFiatHasArrived' });
});

it('closes a trade only with a note and confirmation, and shows a refusal', async () => {
  const resolved = vi.fn();
  const user = userEvent.setup();
  vi.mocked(resolveTransactionReview).mockRejectedValue(new Error('hedge open'));
  render(<ResolveReview id={8} dex="bisq" cex="kraken" canResume={false} canRetryRefill={false} canClose onResolved={resolved} />);
  await user.click(screen.getByText('Resolve parked trade'));
  expect(screen.queryByRole('button', { name: /Resume release/ })).toBeNull();
  const close = screen.getByRole('button', { name: 'Close trade #8' });
  await user.click(screen.getByRole('checkbox'));
  await user.click(close);
  expect(resolveTransactionReview).not.toHaveBeenCalled();
  await user.type(screen.getByRole('textbox'), 'sold the BTC on Kraken');
  await user.click(close);
  expect(resolveTransactionReview).toHaveBeenCalledWith(8, {
    action: 'close', confirmed: true, note: 'sold the BTC on Kraken',
  });
  expect((await screen.findByRole('alert')).textContent).toBe('hedge open');
  expect(resolved).not.toHaveBeenCalled();
});

it('retries a parked refill of a running trade without offering to close it', async () => {
  const resolved = vi.fn();
  const user = userEvent.setup();
  vi.mocked(resolveTransactionReview).mockResolvedValue({ status: 'DexPositionTaken' } as Resolution);
  render(<ResolveReview id={9} dex="bisq" cex="kraken" canResume={false} canRetryRefill canClose={false} onResolved={resolved} />);
  await user.click(screen.getByText('Resolve parked refill'));
  expect(screen.queryByRole('button', { name: /Close trade/ })).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Retry refill for #9' }));
  expect(resolveTransactionReview).not.toHaveBeenCalled();
  await user.click(screen.getByRole('checkbox', { name: /order history on kraken/ }));
  await user.click(screen.getByRole('button', { name: 'Retry refill for #9' }));
  expect(resolveTransactionReview).toHaveBeenCalledWith(9, { action: 'retry_refill', confirmed: true });
  expect(resolved).toHaveBeenCalledWith({ status: 'DexPositionTaken' });
});

import { cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, expect, it, vi } from 'vitest';
import { apiFetch, apiPost } from '../api/client';
import { RecordSettlement, RecoveryCheck, ResolveReview } from './TradeReconciliation';

vi.mock('../api/client', () => ({
  apiFetch: vi.fn(),
  apiPost: vi.fn(),
  errorMessage: () => 'Unavailable',
}));

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it('inspects evidence without sending a financial action', async () => {
  vi.mocked(apiFetch).mockResolvedValue({ status: 'TransactionNeedsReview', observations: ['Withdrawal unverified'] });
  render(<RecoveryCheck id={4} />);
  await userEvent.click(screen.getByText('Inspect recovery evidence'));
  expect(await screen.findByText('Withdrawal unverified')).toBeTruthy();
  expect(apiFetch).toHaveBeenCalledWith('/api/taker-controller/transactions/4/recovery');
  expect(apiPost).not.toHaveBeenCalled();
});

it('requires explicit amounts and attestation before recording a net loss', async () => {
  const saved = vi.fn();
  const user = userEvent.setup();
  vi.mocked(apiPost).mockResolvedValue({ net_eur_cents: -75 });
  render(<RecordSettlement id={9} onSaved={saved} />);
  await user.click(screen.getByText('Record realized P&L'));
  const fields = screen.getAllByRole('spinbutton');
  for (const [i, value] of ['5000', '5050', '-25', '0', '0'].entries()) await user.type(fields[i], value);
  expect(screen.getByText('Realized P&L €-0.75')).toBeTruthy();
  await user.type(screen.getByRole('textbox'), 'ledger-123');
  await user.click(screen.getByRole('button'));
  expect(apiPost).not.toHaveBeenCalled();
  await user.click(screen.getByRole('checkbox'));
  await user.click(screen.getByRole('button'));
  expect(apiPost).toHaveBeenCalledWith('/api/taker-controller/transactions/9/settlement', expect.objectContaining({
    hedge_net_eur_cents: -25, other_fees_eur_cents: 0, all_balances_reconciled: true,
  }));
  expect(saved).toHaveBeenCalledWith({ net_eur_cents: -75 });
});

it('resumes a parked release only after the operator confirms the venue check', async () => {
  const resolved = vi.fn();
  const user = userEvent.setup();
  vi.mocked(apiPost).mockResolvedValue({ status: 'DexFiatHasArrived' });
  render(<ResolveReview id={7} dex="bisq" cex="kraken" canResume canRetryRefill={false} canClose onResolved={resolved} />);
  await user.click(screen.getByText('Resolve parked trade'));
  await user.click(screen.getByRole('button', { name: 'Resume release for #7' }));
  expect(apiPost).not.toHaveBeenCalled();
  await user.click(screen.getByRole('checkbox', { name: /I checked the trade on bisq/ }));
  await user.click(screen.getByRole('button', { name: 'Resume release for #7' }));
  expect(apiPost).toHaveBeenCalledWith('/api/taker-controller/transactions/7/resolve-review', { action: 'resume_release', confirmed: true });
  expect(resolved).toHaveBeenCalledWith({ status: 'DexFiatHasArrived' });
});

it('closes a trade only with a note and confirmation, and shows a refusal', async () => {
  const resolved = vi.fn();
  const user = userEvent.setup();
  vi.mocked(apiPost).mockRejectedValue(new Error('hedge open'));
  render(<ResolveReview id={8} dex="bisq" cex="kraken" canResume={false} canRetryRefill={false} canClose onResolved={resolved} />);
  await user.click(screen.getByText('Resolve parked trade'));
  expect(screen.queryByRole('button', { name: /Resume release/ })).toBeNull();
  const close = screen.getByRole('button', { name: 'Close trade #8' });
  await user.click(screen.getByRole('checkbox'));
  await user.click(close);
  expect(apiPost).not.toHaveBeenCalled();
  await user.type(screen.getByRole('textbox'), 'sold the BTC on Kraken');
  await user.click(close);
  expect(apiPost).toHaveBeenCalledWith('/api/taker-controller/transactions/8/resolve-review', {
    action: 'close', confirmed: true, note: 'sold the BTC on Kraken',
  });
  expect((await screen.findByRole('alert')).textContent).toBe('Unavailable');
  expect(resolved).not.toHaveBeenCalled();
});

it('retries a parked refill of a running trade without offering to close it', async () => {
  const resolved = vi.fn();
  const user = userEvent.setup();
  vi.mocked(apiPost).mockResolvedValue({ status: 'DexPositionTaken' });
  render(<ResolveReview id={9} dex="bisq" cex="kraken" canResume={false} canRetryRefill canClose={false} onResolved={resolved} />);
  await user.click(screen.getByText('Resolve parked refill'));
  expect(screen.queryByRole('button', { name: /Close trade/ })).toBeNull();
  await user.click(screen.getByRole('button', { name: 'Retry refill for #9' }));
  expect(apiPost).not.toHaveBeenCalled();
  await user.click(screen.getByRole('checkbox', { name: /order history on kraken/ }));
  await user.click(screen.getByRole('button', { name: 'Retry refill for #9' }));
  expect(apiPost).toHaveBeenCalledWith('/api/taker-controller/transactions/9/resolve-review', { action: 'retry_refill', confirmed: true });
  expect(resolved).toHaveBeenCalledWith({ status: 'DexPositionTaken' });
});

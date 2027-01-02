import { cleanup, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { render } from '../test/render';
import { afterEach, expect, it, vi } from 'vitest';

const rows = vi.hoisted(() => {
  const base = {
    direction: 'bid', cex: 'kraken', dex: 'bisq', fiat_amount: 300, fiat_currency: 'EUR',
    total_transaction_pnl: null, premium_over_cex_price_to_break_even_prediction: 0,
    created_at: '2026-12-18T12:00:00Z', updated_at: '2026-12-18T12:01:00Z',
  };
  const refill = { ...base, trade_mode: 'hedgeless_double_collateral', btc_pool_refill_status: 'needs_review' };
  return [
    { ...base, id: 51, status: 'TransactionNeedsReview', dex_fiat_arrival: { source: 'operator_manual' } },
    { ...base, id: 52, status: 'CexTradeflowNeedsReview' },
    { ...base, id: 53, status: 'DexPositionTaken' },
    { ...base, id: 54, status: 'TransactionNeedsReview', transaction_complete: true },
    { ...refill, id: 55, status: 'DexPositionTaken', btc_pool_refill_details: { attempts: [{ attempt: 1 }] } },
    { ...refill, id: 56, status: 'DexPositionReleased', btc_pool_refill_details: { attempts: [{ attempt: 1, withdrawal: { withdrawal_id: 'w' } }] } },
  ];
});

vi.mock('../api/client', () => ({
  apiFetch: vi.fn((path: string) => {
    const row = rows.find(r => path.endsWith(`/${r.id}`));
    return Promise.resolve(row ?? { transactions: rows, total: rows.length, limit: 20, offset: 0 });
  }),
  errorMessage: () => 'Unavailable',
}));
vi.mock('../utils/api', () => ({ confirmFiatReceived: vi.fn(), resolveTransactionReview: vi.fn() }));
vi.mock('../hooks/useTimezone', () => ({ useTimezone: () => ({ timezone: 'UTC' }) }));

import { PreferencesProvider } from '../context/PreferencesContext';
import { resolveTransactionReview } from '../utils/api';
import { MmTransactionsLog } from './MmTransactionsLog';

afterEach(cleanup);

it('offers parked trades a way out and leaves running trades alone', async () => {
  const user = userEvent.setup();
  render(<PreferencesProvider><MmTransactionsLog /></PreferencesProvider>);
  await user.click(await screen.findByText('#51'));
  expect(await screen.findByRole('button', { name: 'Resume release for #51' })).toBeTruthy();
  await user.click(screen.getByText('#52'));
  expect(await screen.findByRole('button', { name: 'Close trade #52' })).toBeTruthy();
  expect(screen.queryByRole('button', { name: /Resume release/ })).toBeNull();
  await user.click(screen.getByText('#53'));
  expect(await screen.findByText('Inspect recovery evidence')).toBeTruthy();
  expect(screen.queryByText('Resolve parked trade')).toBeNull();
  expect(screen.getByText('Closed')).toBeTruthy();
});

it('shows the closed trade after the decision', async () => {
  vi.mocked(resolveTransactionReview).mockResolvedValue({
    status: 'CexTradeflowNeedsReview', transaction_complete: true, message: 'Trade closed.',
  } as Awaited<ReturnType<typeof resolveTransactionReview>>);
  const user = userEvent.setup();
  render(<PreferencesProvider><MmTransactionsLog /></PreferencesProvider>);
  await user.click(await screen.findByText('#52'));
  await user.click(await screen.findByText('Resolve parked trade'));
  await user.type(screen.getByRole('textbox'), 'sold by hand');
  await user.click(screen.getByRole('checkbox'));
  await user.click(screen.getByRole('button', { name: 'Close trade #52' }));
  expect(await screen.findByText('Trade closed.')).toBeTruthy();
  expect(screen.getAllByText('Closed')).toHaveLength(2);
});

it('offers a refill retry only while no withdrawal was sent', async () => {
  const user = userEvent.setup();
  render(<PreferencesProvider><MmTransactionsLog /></PreferencesProvider>);
  await user.click(await screen.findByText('#55'));
  expect(await screen.findByRole('button', { name: 'Retry refill for #55' })).toBeTruthy();
  expect(screen.queryByRole('button', { name: /Close trade/ })).toBeNull();
  await user.click(screen.getByText('#56'));
  expect(await screen.findByRole('button', { name: 'Close trade #56' })).toBeTruthy();
  expect(screen.queryByRole('button', { name: /Retry refill/ })).toBeNull();
});

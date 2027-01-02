import { cleanup, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { render } from '../test/render';
import { afterEach, describe, expect, it, vi } from 'vitest';

const baseRow = vi.hoisted(() => ({
  direction: 'bid',
  cex: 'kraken',
  total_transaction_pnl: 0,
  premium_over_cex_price_to_break_even_prediction: 0,
  created_at: '2026-12-18T12:00:00Z',
  updated_at: '2026-12-18T12:01:00Z',
}));

vi.mock('../api/client', () => ({
  apiFetch: vi.fn().mockResolvedValue({
    transactions: [
      { ...baseRow, id: 41, fiat_amount: 250, fiat_currency: 'EUR', dex: 'bisq', status: 'DexPositionTaken', payment_method: 'Revolut' },
      { ...baseRow, id: 42, fiat_amount: 300, fiat_currency: 'EUR', dex: 'hodlhodl', status: 'DexFiatHasArrived' },
      { ...baseRow, id: 43, fiat_amount: 300, fiat_currency: 'EUR', dex: 'hodlhodl', status: 'DexPositionTaken', transaction_complete: true },
      { ...baseRow, id: 44, fiat_amount: 300, fiat_currency: 'EUR', dex: 'robosats', status: 'CexTradeSuccessful' },
    ],
    total: 4,
    limit: 20,
    offset: 0,
  }),
  errorMessage: (err: unknown, fallback: string) => (err instanceof Error ? err.message : fallback),
}));

vi.mock('../utils/api', () => ({
  confirmFiatReceived: vi.fn(),
}));

vi.mock('../hooks/useTimezone', () => ({
  useTimezone: () => ({ timezone: 'UTC' }),
}));

import { MmTransactionsLog } from './MmTransactionsLog';
import { confirmFiatReceived } from '../utils/api';
import { PreferencesProvider } from '../context/PreferencesContext';

function renderLog() {
  return render(<PreferencesProvider><MmTransactionsLog /></PreferencesProvider>);
}

afterEach(() => {
  cleanup();
  vi.mocked(confirmFiatReceived).mockReset();
});

describe('MmTransactionsLog manual fiat confirmation', () => {
  it('offers the button only on open bids waiting for fiat', async () => {
    renderLog();
    await screen.findByText('#41');
    const buttons = screen.getAllByRole('button', { name: 'Fiat received → release' });
    expect(buttons).toHaveLength(1);
  });

  it('shows amount, currency, payment account and DEX, then calls the endpoint', async () => {
    vi.mocked(confirmFiatReceived).mockResolvedValue({
      status: 'accepted', transaction_id: 41, release_enqueued: true, operator: 'kili',
      confirmed_at: '2026-12-18T12:05:00Z', message: 'Fiat marked as received; the release worker will release the BTC.',
      previous_status: 'DexPositionTaken',
    });
    const user = userEvent.setup();
    renderLog();
    await user.click(await screen.findByRole('button', { name: 'Fiat received → release' }));

    const dialog = screen.getByRole('alertdialog');
    expect(within(dialog).getByText('Confirm fiat received for #41?')).toBeTruthy();
    expect(within(dialog).getByText('250 EUR')).toBeTruthy();
    expect(within(dialog).getByText('EUR')).toBeTruthy();
    expect(within(dialog).getByText('Revolut')).toBeTruthy();
    expect(within(dialog).getByText('bisq')).toBeTruthy();

    await user.type(within(dialog).getByRole('textbox'), 'checked Revolut app');
    await user.click(within(dialog).getByRole('button', { name: 'Fiat received → release' }));

    await waitFor(() => expect(confirmFiatReceived).toHaveBeenCalledWith(41, 'checked Revolut app'));
    expect(await screen.findByText(/release worker will release the BTC/)).toBeTruthy();
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Fiat received → release' })).toBeNull();
  });

  it('cancel closes the dialog without calling the endpoint', async () => {
    const user = userEvent.setup();
    renderLog();
    await user.click(await screen.findByRole('button', { name: 'Fiat received → release' }));
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(confirmFiatReceived).not.toHaveBeenCalled();
  });

  it('Escape closes the dialog, but not while a release is being sent', async () => {
    const user = userEvent.setup();
    renderLog();
    await user.click(await screen.findByRole('button', { name: 'Fiat received → release' }));
    await user.keyboard('{Escape}');
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(confirmFiatReceived).not.toHaveBeenCalled();

    vi.mocked(confirmFiatReceived).mockReturnValue(new Promise(() => {}));
    await user.click(screen.getByRole('button', { name: 'Fiat received → release' }));
    await user.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Fiat received → release' }));
    await screen.findByRole('button', { name: 'Confirming…' });
    await user.keyboard('{Escape}');
    expect(screen.getByRole('alertdialog')).toBeTruthy();
  });

  it('shows the server rejection', async () => {
    vi.mocked(confirmFiatReceived).mockRejectedValue(new Error('Fiat arrival for transaction 41 is already confirmed'));
    const user = userEvent.setup();
    renderLog();
    await user.click(await screen.findByRole('button', { name: 'Fiat received → release' }));
    await user.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Fiat received → release' }));
    expect(await screen.findByText(/already confirmed/)).toBeTruthy();
  });
});

import { cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, expect, it, vi } from 'vitest';
import { apiFetch, apiPost } from '../api/client';
import { RecordSettlement, RecoveryCheck } from './TradeReconciliation';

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

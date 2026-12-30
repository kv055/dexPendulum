import { cleanup, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { render } from '../../test/render';
import { afterEach, describe, expect, it, vi } from 'vitest';

const mocks = vi.hoisted(() => ({
  upsertBisqPaymentAccountMapping: vi.fn(),
  upsertHodlHodlInstructionMapping: vi.fn(),
  createHodlHodlInstruction: vi.fn(),
  updatePaymentMethodChatTemplate: vi.fn(),
}));

vi.mock('../../utils/api', async importOriginal => {
  const actual = await importOriginal<typeof import('../../utils/api')>();
  return { ...actual, ...mocks };
});

import type { DexConnectionMethod } from '../../api/takerControllerContract';
import { DexConnectionsPanel } from './DexConnectionsPanel';
import { connectionCounts } from './dexConnectionCounts';

const method: DexConnectionMethod = {
  payment_method_id: 12,
  name: 'Revolut',
  category: 'Fiat Transmitter',
  account_id: 50,
  account_provider: 'Revolut',
  currencies: ['EUR'],
  venues: [
    {
      dex: 'bisq', label: 'Bisq', status: 'missing', offered: true,
      summary: "A matching Bisq payment account exists but isn't linked yet.",
      bisq: { links: [], candidates: [{ id: 'acc-rev', account_name: 'Revolut Revolut', payment_method_id: 'REVOLUT', trade_currency: 'EUR' }] },
    },
    { dex: 'robosats', label: 'RoboSats', status: 'connected', offered: true, summary: 'Payment details are sent from the saved chat message.', chat: { template: 'Pay @me' } },
    {
      dex: 'hodlhodl', label: 'HodlHodl', status: 'missing', offered: true, summary: 'No HodlHodl payment instruction is selected for this method.',
      hodlhodl: { method_options: [{ id: '52', name: 'Revolut', type: 'Online payment system' }], candidates: [
        { id: 'pmi-sepa', name: 'My SEPA', payment_method_id: 'pm-s', payment_method_name: 'SEPA', matches: false },
        { id: 'pmi-rev', name: 'My Revolut', payment_method_id: 'pm-r', payment_method_name: 'Revolut', matches: true },
      ] },
    },
    { dex: 'peachbitcoin', label: 'Peach', status: 'unsupported', offered: true, summary: 'Monitoring only.' },
  ],
};

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('DexConnectionsPanel', () => {
  it('shows each DEX status and counts only tradable venues', () => {
    render(<DexConnectionsPanel method={method} venueErrors={{}} onChanged={() => {}} />);
    expect(screen.getByText('Connected')).toBeTruthy();
    expect(screen.getAllByText('Not connected')).toHaveLength(2);
    expect(screen.getByText('Monitoring only')).toBeTruthy();
    expect(connectionCounts(method)).toEqual({ connected: 1, total: 3, problems: 0 });
  });

  it('links the matching Bisq account for its currency', async () => {
    const onChanged = vi.fn();
    mocks.upsertBisqPaymentAccountMapping.mockResolvedValue({});
    render(<DexConnectionsPanel method={method} venueErrors={{}} onChanged={onChanged} />);
    await userEvent.click(screen.getAllByRole('button', { name: 'Connect' })[0]);
    await userEvent.click(screen.getByRole('button', { name: 'Use for EUR trades' }));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(mocks.upsertBisqPaymentAccountMapping).toHaveBeenCalledWith({
      payment_method_name: 'Revolut', currency: 'EUR', bisq_payment_account_id: 'acc-rev', local_account_id: 50,
    });
  });

  it('only offers HodlHodl instructions for the same payment method', async () => {
    mocks.upsertHodlHodlInstructionMapping.mockResolvedValue({});
    render(<DexConnectionsPanel method={method} venueErrors={{}} onChanged={() => {}} />);
    await userEvent.click(screen.getAllByRole('button', { name: 'Connect' })[1]);
    const select = screen.getByRole('combobox', { name: 'HodlHodl payment instruction for Revolut' });
    expect(select.querySelectorAll('option')).toHaveLength(1);
    await userEvent.click(screen.getByRole('button', { name: 'Use this instruction' }));
    await waitFor(() => expect(mocks.upsertHodlHodlInstructionMapping).toHaveBeenCalledWith({
      payment_method_name: 'Revolut', hodlhodl_instruction_id: 'pmi-rev',
    }));
  });

  it('creates a HodlHodl instruction for the matching HodlHodl method', async () => {
    mocks.createHodlHodlInstruction.mockResolvedValue({});
    const noInstructions: DexConnectionMethod = {
      ...method,
      venues: method.venues.map(venue => venue.dex === 'hodlhodl'
        ? { ...venue, hodlhodl: { candidates: [], method_options: [{ id: '52', name: 'Revolut', type: 'Online payment system' }] } }
        : venue),
    };
    render(<DexConnectionsPanel method={noInstructions} venueErrors={{}} onChanged={() => {}} />);
    await userEvent.click(screen.getAllByRole('button', { name: 'Connect' })[1]);
    const create = screen.getByRole('button', { name: 'Create on HodlHodl and use it' }) as HTMLButtonElement;
    expect(create.disabled).toBe(true);
    await userEvent.type(screen.getByRole('textbox', { name: 'Payment details shown to the buyer' }), 'Revolut @seller');
    await userEvent.click(create);
    await waitFor(() => expect(mocks.createHodlHodlInstruction).toHaveBeenCalledWith({
      payment_method_name: 'Revolut', hodlhodl_payment_method_id: '52', name: 'Revolut payouts', details: 'Revolut @seller',
    }));
  });

  it('renders Peach status without an editor toggle when payout details derive from the linked account', () => {
    const withPeach: DexConnectionMethod = {
      ...method,
      venues: method.venues.map(venue => venue.dex === 'peachbitcoin'
        ? { ...venue, status: 'connected', summary: 'Sends PGP-encrypted revolut payout details from the linked Revolut account.' }
        : venue),
    };
    render(<DexConnectionsPanel method={withPeach} venueErrors={{}} onChanged={() => {}} />);
    expect(screen.getByText('Sends PGP-encrypted revolut payout details from the linked Revolut account.')).toBeTruthy();
    expect(connectionCounts(withPeach)).toEqual({ connected: 2, total: 4, problems: 0 });
    expect(screen.getAllByRole('button', { name: 'Change' })).toHaveLength(1);
  });

  it('saves a chat message as an active bid template', async () => {
    mocks.updatePaymentMethodChatTemplate.mockResolvedValue({ chat_templates: [] });
    render(<DexConnectionsPanel method={method} venueErrors={{}} onChanged={() => {}} />);
    await userEvent.click(screen.getByRole('button', { name: 'Change' }));
    const box = screen.getByRole('textbox', { name: 'RoboSats chat message for Revolut' });
    await userEvent.clear(box);
    await userEvent.type(box, 'Revolut @seller');
    await userEvent.click(screen.getByRole('button', { name: 'Save message' }));
    await waitFor(() => expect(mocks.updatePaymentMethodChatTemplate).toHaveBeenCalledWith(12, 'robosats', {
      template: 'Revolut @seller', is_active: true, trade_direction: 'bid',
    }));
  });
});

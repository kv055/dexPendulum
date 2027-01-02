import { cleanup, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import type { QueryClient } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render, stubWideScreen } from '../test/render';

const mocks = vi.hoisted(() => ({
  fetchTradingAccounts: vi.fn(),
  fetchPaymentMethods: vi.fn(),
  fetchServiceVersions: vi.fn(),
  revealTradingAccountCredentials: vi.fn(),
  revealTradingAccountSecrets: vi.fn(),
  updateAccount: vi.fn(),
  updateBankAccount: vi.fn(),
  deleteAccount: vi.fn(),
  fetchBisqPaymentAccounts: vi.fn(),
  fetchBisqPaymentMethods: vi.fn(),
  fetchBisqPaymentAccountMappings: vi.fn(),
  fetchBisqPaymentAccountForm: vi.fn(),
  createBisqPaymentAccount: vi.fn(),
  upsertBisqPaymentAccountMapping: vi.fn(),
}));

vi.mock('../utils/api', async importOriginal => ({ ...await importOriginal<typeof import('../utils/api')>(), ...mocks }));
vi.mock('../components/TelegramBotSection', () => ({ TelegramBotSection: () => null }));
vi.mock('../components/PhonePushSetupSection', () => ({ PhonePushSetupSection: () => null }));

import { FiltersProvider } from '../context/FiltersContext';
import { TradingAccountsPanel } from './TradingAccountsPanel';

const MASK = '***';
const stamps = { created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z' };
const bank = {
  id: 5, account_id: 1, label: 'Main', owner_name: MASK, currency: 'EUR', country: 'DE', scheme: 'iban_bic',
  details: { iban: MASK, bic: MASK }, is_active: true, ...stamps,
};
const n26 = {
  id: 1, provider: 'N26', category: 'Bank', payment_priority: 1, is_active: true, notification_channels: ['push'],
  email: MASK, password: MASK, phone: MASK, payment_tag: null, is_healthy: true, last_health_check: null,
  totp_secrets: [], passkey_credentials: [], seeds: [], api_keys: [], account_file_backup: null, lnd_channel_backup: null,
  bank_accounts: [bank], ...stamps,
};
const wise = { ...n26, id: 2, provider: 'Wise', category: 'Fiat Transmitter', payment_priority: 2, bank_accounts: [] };
const sepa = {
  id: 10, name: 'SEPA', is_active: true, is_linked: true, merge_regex: null, alias_list: [], sources: [], currencies: [], category: 'Bank',
  account_id: 1, priority: 0, match_order: 0, popularity: 0, link_label: 'N26', ...stamps,
};
const SECRETS = { email: 'owner@bank.test', password: 'hunter2-password', phone: '+49-151-secret', payment_tag: null };
const IBAN = 'DE89370400440532013000';

function cachedText(client: QueryClient) {
  return JSON.stringify([
    client.getQueryCache().getAll().map(query => [query.queryKey, query.state.data]),
    client.getMutationCache().getAll().map(mutation => mutation.state),
  ]);
}

function renderPanel() {
  return render(
    <FiltersProvider offers={[]} loading={false} groups={[]} hideZeroTrustScore={false}>
      <TradingAccountsPanel />
    </FiltersProvider>,
  );
}

beforeEach(() => {
  mocks.fetchTradingAccounts.mockResolvedValue([n26, wise]);
  mocks.fetchPaymentMethods.mockResolvedValue({ payment_methods: [sepa] });
  mocks.fetchServiceVersions.mockResolvedValue({});
  mocks.revealTradingAccountCredentials.mockResolvedValue(SECRETS);
  mocks.revealTradingAccountSecrets.mockResolvedValue({
    ...n26, ...SECRETS, bank_accounts: [{ ...bank, owner_name: 'Olga Owner', details: { iban: IBAN, bic: 'COBADEFFXXX' } }],
  });
  mocks.updateAccount.mockResolvedValue(n26);
  mocks.updateBankAccount.mockResolvedValue(bank);
  mocks.deleteAccount.mockResolvedValue({ ok: true });
  stubWideScreen();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.resetAllMocks();
  window.localStorage.clear();
});

describe('TradingAccountsPanel', () => {
  it('sends the mask back for every credential that was not edited', async () => {
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByRole('button', { name: 'Edit' }));
    const phone = screen.getByLabelText('Phone');
    expect(phone).toHaveProperty('value', MASK);
    await user.clear(phone);
    await user.type(phone, '+49 30 1234');
    await user.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(mocks.updateAccount).toHaveBeenCalledTimes(1));
    expect(mocks.updateAccount).toHaveBeenCalledWith(1, {
      provider: 'N26', category: 'Bank', email: MASK, password: MASK, phone: '+49 30 1234', payment_tag: '',
    });
  });

  it('sends the masks when only a notification channel or the active flag changes', async () => {
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByRole('checkbox', { name: 'Email' }));
    await waitFor(() => expect(mocks.updateAccount).toHaveBeenCalledWith(1, {
      provider: 'N26', category: 'Bank', email: MASK, password: MASK, phone: MASK, payment_tag: '', notification_channels: ['push', 'email'],
    }));
    await user.click(screen.getByRole('switch', { name: 'Deactivate N26' }));
    await waitFor(() => expect(mocks.updateAccount).toHaveBeenLastCalledWith(1, {
      provider: 'N26', category: 'Bank', email: MASK, password: MASK, phone: MASK, payment_tag: MASK, is_active: false,
    }));
  });

  it('keeps revealed secrets out of the query and mutation caches', async () => {
    const user = userEvent.setup();
    const { queryClient } = renderPanel();
    await user.click((await screen.findAllByRole('button', { name: 'Show value' }))[1]);
    expect(await screen.findByText(SECRETS.password)).toBeTruthy();

    await user.click(screen.getByTestId('account-detail-tab-methods'));
    await user.click(screen.getByRole('button', { name: /^Bank Accounts/ }));
    // The first Edit button belongs to the account itself.
    await user.click(screen.getAllByRole('button', { name: 'Edit' })[1]);
    expect(await screen.findByDisplayValue(IBAN)).toBeTruthy();

    const cached = cachedText(queryClient);
    for (const secret of [SECRETS.password, SECRETS.email, SECRETS.phone, IBAN, 'Olga Owner']) expect(cached).not.toContain(secret);
  });

  it('does not repeat a failed change and shows its error', async () => {
    mocks.updateAccount.mockRejectedValue(new Error('Database is read-only'));
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByRole('switch', { name: 'Deactivate N26' }));
    expect(await screen.findByText('Database is read-only')).toBeTruthy();
    expect(mocks.updateAccount).toHaveBeenCalledTimes(1);
  });

  it('deletes an account only after the confirmation in the menu', async () => {
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByRole('button', { name: 'More actions' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Delete account…' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Cancel' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Delete account…' }));
    expect(mocks.deleteAccount).not.toHaveBeenCalled();
    await user.click(await screen.findByRole('menuitem', { name: 'Confirm delete' }));
    await waitFor(() => expect(mocks.deleteAccount).toHaveBeenCalledWith(1));
    expect(mocks.deleteAccount).toHaveBeenCalledTimes(1);
  });

  it('shows the details in a dialog on a narrow screen and closes it with Escape', async () => {
    vi.restoreAllMocks();
    const user = userEvent.setup();
    renderPanel();
    await user.click(await screen.findByTestId('account-summary-card-2'));
    const dialog = await screen.findByRole('dialog', { name: /wise/i });
    expect(within(dialog).getByTestId('account-detail-pane')).toBeTruthy();
    expect(dialog.contains(document.activeElement)).toBe(true);
    await user.keyboard('{Escape}');
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('prefills a Bisq account from the linked bank account and creates it once', async () => {
    window.localStorage.setItem('tradingAccounts.activeTab', 'trading');
    mocks.fetchBisqPaymentAccounts.mockResolvedValue({ payment_accounts: [] });
    mocks.fetchBisqPaymentMethods.mockResolvedValue({ payment_methods: [{ id: 'SEPA' }] });
    mocks.fetchBisqPaymentAccountMappings.mockResolvedValue({ mappings: [] });
    mocks.fetchBisqPaymentAccountForm.mockResolvedValue({
      payment_method_id: 'SEPA', supported: true,
      fields: { paymentMethodId: 'SEPA', accountName: 'your account name', holderName: 'your name', iban: 'your iban', salt: '' },
    });
    mocks.createBisqPaymentAccount.mockRejectedValue(new Error('Bisq rejected the IBAN'));
    const user = userEvent.setup();
    const { queryClient } = renderPanel();
    await user.click(await screen.findByTestId('account-detail-tab-methods'));
    await user.click(screen.getByRole('button', { name: /Saved payment methods/ }));
    await user.selectOptions(await screen.findByLabelText('Bisq 1 payment method'), 'SEPA');
    expect(await screen.findByDisplayValue(IBAN)).toBeTruthy();
    expect(cachedText(queryClient)).not.toContain(IBAN);

    const review = screen.getByRole('button', { name: 'Review payment account' });
    await waitFor(() => expect(review).toHaveProperty('disabled', false));
    await user.click(review);
    await user.dblClick(screen.getByRole('button', { name: 'Create and link payment account' }));
    expect(await screen.findByText('Bisq rejected the IBAN')).toBeTruthy();
    expect(mocks.createBisqPaymentAccount).toHaveBeenCalledWith({
      payment_method_id: 'SEPA',
      fields: { paymentMethodId: 'SEPA', accountName: 'SEPA N26', holderName: 'Olga Owner', iban: IBAN, salt: '' },
    });
    expect(mocks.upsertBisqPaymentAccountMapping).not.toHaveBeenCalled();
    // The entered values stay for a correction.
    await user.click(screen.getByRole('button', { name: 'Back to edit' }));
    expect(screen.getByDisplayValue(IBAN)).toBeTruthy();
  });
});

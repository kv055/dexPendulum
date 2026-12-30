import { cleanup, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { render, stubWideScreen } from '../test/render';

const mocks = vi.hoisted(() => ({
  fetchTradingAccounts: vi.fn(),
  fetchPaymentMethods: vi.fn(),
  revealTradingAccountSecrets: vi.fn(),
  updateBankAccount: vi.fn(),
}));

vi.mock('../utils/api', async importOriginal => {
  const actual = await importOriginal<typeof import('../utils/api')>();
  return { ...actual, ...mocks };
});

vi.mock('../components/TelegramBotSection', () => ({ TelegramBotSection: () => null }));
vi.mock('../components/PhonePushSetupSection', () => ({ PhonePushSetupSection: () => null }));

import { FiltersProvider } from '../context/FiltersContext';
import { TradingAccountsPanel } from './TradingAccountsPanel';

const ibanA = 'DE89370400440532013000';
const ibanB = 'DE44500105175407324931';

function makeBankAccount(iban: string, bic: string, masked = false) {
  return {
    id: 101,
    trading_account_id: 5,
    label: 'Primary SEPA',
    owner_name: masked ? '***' : 'Jane Doe',
    currency: 'EUR',
    country: 'DE',
    scheme: 'iban_bic',
    details: {
      iban: masked ? '***' : iban,
      bic: masked ? '***' : bic,
    },
    is_active: true,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  };
}

function makeAccount(iban: string, bic: string, masked = false) {
  return {
    id: 5,
    provider: 'Wise',
    category: 'Bank',
    payment_priority: 0,
    is_active: true,
    notification_channels: null,
    email: null,
    password: null,
    phone: null,
    payment_tag: null,
    is_healthy: true,
    last_health_check: null,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    totp_secrets: [],
    passkey_credentials: [],
    seeds: [],
    api_keys: [],
    account_file_backup: null,
    lnd_channel_backup: null,
    bank_accounts: [makeBankAccount(iban, bic, masked)],
  };
}

function renderPanel() {
  return render(
    <FiltersProvider offers={[]} loading={false} groups={[]} hideZeroTrustScore={false}>
      <TradingAccountsPanel />
    </FiltersProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  vi.restoreAllMocks();
  window.localStorage.clear();
});

describe('TradingAccountsPanel bank account edit cache invalidation', () => {
  it('invalidates cached bank secrets after save so a follow-up edit does not restore an old IBAN', async () => {
    let storedIban = ibanA;
    let storedBic = 'COBADEFFXXX';

    mocks.fetchTradingAccounts.mockImplementation(async () => [makeAccount(storedIban, storedBic, true)]);
    mocks.fetchPaymentMethods.mockResolvedValue({ payment_methods: [] });
    mocks.revealTradingAccountSecrets.mockImplementation(async () => makeAccount(storedIban, storedBic, false));
    mocks.updateBankAccount.mockImplementation(async (_id: number, payload: { details: { iban: string; bic: string } }) => {
      storedIban = payload.details.iban;
      storedBic = payload.details.bic;
      return makeBankAccount(storedIban, storedBic, true);
    });

    stubWideScreen();
    const user = userEvent.setup();
    renderPanel();

    await user.click(await screen.findByRole('tab', { name: /Payments/ }));
    await user.click(await screen.findByTestId('account-summary-card-5'));
    await user.click(screen.getAllByTestId('account-detail-tab-methods')[0]);
    await user.click(screen.getAllByRole('button', { name: /Bank Accounts/ })[0]);

    const bankCard = () => screen.getAllByText('Primary SEPA')[0].closest('.rounded-md') as HTMLElement;

    // First edit: update IBAN A -> IBAN B
    await user.click(within(bankCard()).getByRole('button', { name: 'Edit' }));
    const ibanInput1 = await within(bankCard()).findByPlaceholderText<HTMLInputElement>('IBAN');
    expect(ibanInput1.value).toBe(ibanA);
    await user.clear(ibanInput1);
    await user.click(ibanInput1);
    await user.paste(ibanB);
    await user.click(within(bankCard()).getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(mocks.updateBankAccount).toHaveBeenCalledTimes(1));
    expect(mocks.updateBankAccount).toHaveBeenLastCalledWith(
      101,
      expect.objectContaining({ details: expect.objectContaining({ iban: ibanB }) }),
    );

    // Second edit without page reload: update BIC and verify IBAN B is preserved, not stale IBAN A
    await user.click(await within(bankCard()).findByRole('button', { name: 'Edit' }));
    const ibanInput2 = await within(bankCard()).findByPlaceholderText<HTMLInputElement>('IBAN');
    expect(ibanInput2.value).toBe(ibanB);
    expect(mocks.revealTradingAccountSecrets).toHaveBeenCalledTimes(2);

    const bicInput = within(bankCard()).getByPlaceholderText('BIC');
    await user.clear(bicInput);
    await user.click(bicInput);
    await user.paste('DEUTDEFFXXX');
    await user.click(within(bankCard()).getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(mocks.updateBankAccount).toHaveBeenCalledTimes(2));
    expect(mocks.updateBankAccount).toHaveBeenLastCalledWith(
      101,
      expect.objectContaining({ details: { iban: ibanB, bic: 'DEUTDEFFXXX' } }),
    );
    // The full panel is slow to render, so a busy CI runner needs more than the default 5 s.
  }, 20_000);
});

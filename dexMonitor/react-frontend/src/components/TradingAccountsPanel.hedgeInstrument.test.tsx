import { cleanup, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { render } from '../test/render';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CEXPermissionsContext, type CEXPermissionExchange, type CEXPermissionsContextValue } from '../hooks/useCEXPermissions';

const mocks = vi.hoisted(() => ({
  fetchTradingAccounts: vi.fn(),
  fetchPaymentMethods: vi.fn(),
  fetchCexBalances: vi.fn(),
  fetchCexDepositAddresses: vi.fn(),
  fetchCexWithdrawalAddresses: vi.fn(),
  fetchCexHedgePositions: vi.fn(),
  updatePolicy: vi.fn(),
  reloadPermissions: vi.fn(),
}));

vi.mock('../utils/api', async importOriginal => {
  const actual = await importOriginal<typeof import('../utils/api')>();
  return {
    ...actual,
    fetchTradingAccounts: mocks.fetchTradingAccounts,
    fetchPaymentMethods: mocks.fetchPaymentMethods,
    fetchCexBalances: mocks.fetchCexBalances,
    fetchCexDepositAddresses: mocks.fetchCexDepositAddresses,
    fetchCexWithdrawalAddresses: mocks.fetchCexWithdrawalAddresses,
    fetchCexHedgePositions: mocks.fetchCexHedgePositions,
  };
});

vi.mock('../components/TelegramBotSection', () => ({ TelegramBotSection: () => null }));
vi.mock('../components/PhonePushSetupSection', () => ({ PhonePushSetupSection: () => null }));

import { FiltersProvider } from '../context/FiltersContext';
import { TradingAccountsPanel } from './TradingAccountsPanel';

const binanceAccount = {
  id: 42,
  provider: 'Binance',
  category: 'CEX',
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
  api_keys: [{ id: 1, account_id: 42, name: 'Main', api_key: '****', has_api_secret: true, has_passphrase: false, is_active: true, is_healthy: true, permissions: null, permission_check_error: null, last_health_check: null, created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z' }],
  account_file_backup: null,
  lnd_channel_backup: null,
  bank_accounts: [],
};

function makeBinanceExchange(override = ''): CEXPermissionExchange {
  return {
    account_id: 42,
    provider: 'Binance',
    exchange: 'binance',
    cost_supported: true,
    execution_supported: true,
    active_key_count: 1,
    permissions_checked_at: null,
    default_hedge_instrument: 'BTCUSDT',
    active_hedge_instrument: override || 'BTCUSDT',
    supported_hedge_instruments: [
      { symbol: 'BTCUSDT', quote_asset: 'USDT', label: 'BTC/USDT Perpetual (USD-M)', is_default: true },
      { symbol: 'BTCUSDC', quote_asset: 'USDC', label: 'BTC/USDC Perpetual (USD-M, EEA/MiCA)' },
    ],
    policy: {
      spot_enabled: true,
      hedge_enabled: true,
      hedge_instrument: override || undefined,
    },
    spot: { supported: true, policy_enabled: true, available: true, effective_enabled: true, blocking_permissions: [], blockers: [] },
    hedge: { supported: true, policy_enabled: true, available: true, effective_enabled: true, blocking_permissions: [], blockers: [] },
  };
}

function renderPanel(exchange: CEXPermissionExchange) {
  const ctxValue: CEXPermissionsContextValue = {
    exchanges: [exchange],
    loading: false,
    ready: true,
    error: null,
    revision: 0,
    updating: null,
    reload: mocks.reloadPermissions,
    updatePolicy: mocks.updatePolicy,
  };
  return render(
    <CEXPermissionsContext.Provider value={ctxValue}>
      <FiltersProvider offers={[]} loading={false} groups={[]} hideZeroTrustScore={false}>
        <TradingAccountsPanel />
      </FiltersProvider>
    </CEXPermissionsContext.Provider>,
  );
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  window.localStorage.clear();
});

describe('TradingAccountsPanel futures hedge instrument control', () => {
  it('shows default instrument and allows switching to BTCUSDC and resetting to default', async () => {
    mocks.fetchTradingAccounts.mockResolvedValue([binanceAccount]);
    mocks.fetchPaymentMethods.mockResolvedValue({ payment_methods: [] });
    mocks.fetchCexBalances.mockResolvedValue({ bitcoin: { asset: 'BTC', available: 0.01, total: 0.01 }, fiat: [{ asset: 'EUR', available: 500, total: 500 }], source: 'binance' });
    mocks.fetchCexDepositAddresses.mockResolvedValue([]);
    mocks.fetchCexWithdrawalAddresses.mockResolvedValue([]);
    mocks.fetchCexHedgePositions.mockResolvedValue({ active: [], past: [] });
    mocks.updatePolicy.mockResolvedValue(undefined);

    const user = userEvent.setup();
    renderPanel(makeBinanceExchange(''));

    await user.click(await screen.findByRole('tab', { name: /Trading/ }));
    await user.click(await screen.findByTestId('account-summary-card-42'));

    const select = (await screen.findAllByLabelText('Binance futures hedge instrument'))[0] as HTMLSelectElement;
    expect(select.value).toBe('BTCUSDT');
    expect(screen.queryByRole('button', { name: 'Reset to default' })).toBeNull();

    await user.selectOptions(select, 'BTCUSDC');
    await waitFor(() => {
      expect(mocks.updatePolicy).toHaveBeenCalledWith('binance', {
        spot_enabled: true,
        hedge_enabled: true,
        hedge_instrument: 'BTCUSDC',
      });
    });

    cleanup();
    renderPanel(makeBinanceExchange('BTCUSDC'));
    await user.click(await screen.findByTestId('account-summary-card-42'));

    const resetBtn = (await screen.findAllByRole('button', { name: /Reset to default/ }))[0];
    await user.click(resetBtn);
    await waitFor(() => {
      expect(mocks.updatePolicy).toHaveBeenCalledWith('binance', {
        spot_enabled: true,
        hedge_enabled: true,
        hedge_instrument: '',
      });
    });
  });
});

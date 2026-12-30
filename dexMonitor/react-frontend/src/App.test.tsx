import { act, cleanup, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { clearEditionMeta, setPublicEditionMeta } from './test/edition';
import { render } from './test/render';

const statisticsFails = vi.hoisted(() => ({ now: false }));

vi.mock('./components/TakerOpportunities', () => ({ TakerOpportunities: () => <p>insights view</p> }));
vi.mock('./components/StatisticsView', () => ({
  StatisticsView: () => {
    if (statisticsFails.now) throw new Error('statistics broke');
    return <p>statistics view</p>;
  },
}));
vi.mock('./features/resources/ResourcesView', () => ({ ResourcesView: () => <p>resources view</p> }));
vi.mock('./components/AppSettingsPage', () => ({ AppSettingsPage: () => <p>settings view</p> }));
vi.mock('./components/TradingAccountsPanel', () => ({ TradingAccountsPanel: () => <p>accounts view</p> }));
vi.mock('./components/PaymentMethodsPanel', () => ({ PaymentMethodsPanel: () => null }));
vi.mock('./components/MmTransactionsLog', () => ({ MmTransactionsLog: () => <p>transactions view</p> }));
vi.mock('./components/LiquidityWorkspace', () => ({ LiquidityWorkspace: () => null }));

import App from './App';

function open(hash: string) {
  window.location.hash = hash;
  return render(<App />);
}

describe('tab URLs', () => {
  beforeEach(() => {
    vi.stubGlobal('__COMMIT_HASH__', 'abc1234');
    vi.stubGlobal('__COMMIT_DATE__', '');
    vi.stubGlobal('WebSocket', class { close() {} });
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => (
      String(input).includes('/api/auth/me') ? Response.json({ username: 'alice' }) : new Response('{}', { status: 503 })
    )));
  });
  afterEach(() => {
    cleanup();
    clearEditionMeta();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    statisticsFails.now = false;
    window.location.hash = '';
  });

  it.each([
    ['', 'insights view'],
    ['#/statistics', 'statistics view'],
    ['#/trading-accounts', 'accounts view'],
    ['#/taker-controller', 'transactions view'],
    ['#/settings', 'settings view'],
  ])('opens %j on its tab', async (hash, view) => {
    open(hash);
    expect(await screen.findByText(view)).toBeTruthy();
  });

  it.each(['#/resources', '#/no-such-tab'])('falls back to the first tab for %s', async hash => {
    open(hash);
    expect(await screen.findByText('insights view')).toBeTruthy();
    await waitFor(() => expect(window.location.hash).toBe('#/'));
  });

  it.each(['#/settings', '#/trading-accounts', '#/taker-controller'])('does not open %s in the public edition', async hash => {
    setPublicEditionMeta();
    open(hash);
    expect(await screen.findByText('insights view')).toBeTruthy();
  });

  it('opens the resources tab in the public edition', async () => {
    setPublicEditionMeta();
    open('#/resources');
    expect(await screen.findByText('resources view')).toBeTruthy();
  });

  it('follows tab clicks and the back button', async () => {
    open('');
    await screen.findByText('insights view');
    await userEvent.click(screen.getByRole('link', { name: 'Statistics' }));
    expect(await screen.findByText('statistics view')).toBeTruthy();
    expect(window.location.hash).toBe('#/statistics');
    expect(screen.getByRole('link', { name: 'Statistics' }).getAttribute('aria-current')).toBe('page');
    act(() => window.history.back());
    expect(await screen.findByText('insights view')).toBeTruthy();
    expect(screen.queryByText('statistics view')).toBeNull();
  });

  it('does not carry the error of one tab over to the next', async () => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
    statisticsFails.now = true;
    open('#/statistics');
    expect(await screen.findByText('statistics broke')).toBeTruthy();
    await userEvent.click(screen.getByRole('link', { name: 'Settings' }));
    expect(await screen.findByText('settings view')).toBeTruthy();
    expect(screen.queryByText('statistics broke')).toBeNull();
  });
});

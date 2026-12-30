import { isPublicEdition } from './edition';

export type Tab = 'insights' | 'statistics' | 'resources' | 'trading' | 'takercontroller' | 'settings';

/**
 * The top-level tabs and their URLs, which follow the # (`/#/statistics`): the
 * server knows only `/`. A tab without an edition is in both deployments.
 */
const TABS: { id: Tab; path: string; label: string; color: string; edition?: 'public' | 'trading' }[] = [
  { id: 'insights', path: '/', label: 'dex Monitor', color: 'text-blue' },
  { id: 'statistics', path: '/statistics', label: 'Statistics', color: 'text-peach' },
  { id: 'resources', path: '/resources', label: 'Resources', color: 'text-green', edition: 'public' },
  { id: 'trading', path: '/trading-accounts', label: 'Trading Accounts', color: 'text-purple', edition: 'trading' },
  { id: 'takercontroller', path: '/taker-controller', label: 'dex Taker Controller', color: 'text-green', edition: 'trading' },
  { id: 'settings', path: '/settings', label: 'Settings', color: 'text-muted', edition: 'trading' },
];

/** The tabs of this deployment. The header and the routes both use it, so a hidden tab has no URL either. */
export function visibleTabs() {
  const edition = isPublicEdition() ? 'public' : 'trading';
  return TABS.filter(tab => !tab.edition || tab.edition === edition);
}

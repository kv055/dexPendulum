import { describe, expect, it } from 'vitest';

import { depositPctValue, formatPercentAxis, selectPremiumScatterPoints } from './OfferLifecyclePremiumChartMath';
import type { OfferLifecyclePremiumPoint } from '../types';

const points: OfferLifecyclePremiumPoint[] = [
  {
    lifecycle_hours: 1,
    premium_rate_pct: 2.5,
    volume_btc: 0.01,
    counterparty_stake_btc: 0.0045,
    counterparty_stake_pct: 0.03,
    exchange: 'robosats',
    direction: 'ask',
    is_live: true,
  },
  {
    lifecycle_hours: 4,
    premium_rate_pct: 1.8,
    volume_btc: 0.2,
    exchange: 'hodlhodl',
    direction: 'ask',
    is_live: false,
  },
  {
    lifecycle_hours: 2,
    premium_rate_pct: -0.5,
    volume_btc: 0.03,
    counterparty_stake_btc: 0.01,
    counterparty_stake_pct: 0.05,
    exchange: 'bisq',
    direction: 'bid',
    is_live: true,
  },
  {
    lifecycle_hours: 3,
    premium_rate_pct: 3.1,
    volume_btc: 0.05,
    counterparty_stake_btc: 0,
    counterparty_stake_pct: 0,
    exchange: 'bisq',
    direction: 'ask',
    is_live: false,
  },
];

describe('selectPremiumScatterPoints', () => {
  it('keeps every positive-premium offer on lifecycle and volume charts', () => {
    expect(selectPremiumScatterPoints(points, 'lifecycle').map(point => point.exchange)).toEqual([
      'robosats',
      'hodlhodl',
      'bisq',
    ]);
    expect(selectPremiumScatterPoints(points, 'volume')).toHaveLength(3);
  });

  it('includes non-premium offers when the Insights category asks for them', () => {
    expect(selectPremiumScatterPoints(points, 'lifecycle', true).map(point => point.exchange)).toEqual([
      'robosats',
      'hodlhodl',
      'bisq',
      'bisq',
    ]);
  });

  it('omits null and non-positive counterparty deposits from both deposit charts', () => {
    expect(selectPremiumScatterPoints(points, 'depositBtc').map(point => point.exchange)).toEqual([
      'robosats',
    ]);
    expect(selectPremiumScatterPoints(points, 'depositPct').map(point => point.exchange)).toEqual([
      'robosats',
    ]);
  });
});

describe('depositPctValue', () => {
  it('converts the stored fraction to percent, including values above 1', () => {
    expect(depositPctValue({ ...points[0], counterparty_stake_pct: 0.03 })).toBeCloseTo(3);
    // Bisq's deposit floor: 0.015 BTC on a 0.01 BTC trade is 150%, not 1.5%.
    expect(depositPctValue({ ...points[0], counterparty_stake_pct: 1.5 })).toBeCloseTo(150);
    expect(depositPctValue({ ...points[0], counterparty_stake_pct: 0 })).toBeNaN();
  });
});

describe('formatPercentAxis', () => {
  it('keeps zeros that are part of the integer', () => {
    expect(formatPercentAxis(150)).toBe('150%');
    expect(formatPercentAxis(100)).toBe('100%');
    expect(formatPercentAxis(30)).toBe('30%');
    expect(formatPercentAxis(15)).toBe('15%');
  });

  it('shows one decimal below 10 and drops a trailing .0', () => {
    expect(formatPercentAxis(3)).toBe('3%');
    expect(formatPercentAxis(2.5)).toBe('2.5%');
    expect(formatPercentAxis(0)).toBe('0%');
  });
});

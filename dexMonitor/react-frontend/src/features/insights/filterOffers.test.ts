import { describe, expect, it } from 'vitest';
import { INITIAL_FILTERS } from '../../context/filtersState';
import type { LiveOfferScenario, LiveOfferScenarioCosts, Offer } from '../../types';
import { applyOfferFilters, countOffersByPaymentMethod } from './filterOffers';

function offer(id: number, premium: number, methods: string[], estimatedProfitFiat = 0): Offer {
  return {
    id, exchange: 'bisq', direction: 'bid', payment_methods: methods,
    offer_id: String(id), net_premium_percent: premium, estimated_profit_fiat: estimatedProfitFiat,
  };
}

// A bid offer while no hedge venue is enabled: the hedgefull scenario has no
// route (net 0) and only the hedgeless variant carries the spot-only economics.
function noHedgeRouteOffer(id: number, hedgelessNetPct: number, hedgelessProfitFiat: number): Offer {
  const costs = {} as LiveOfferScenarioCosts;
  const fullVolume: LiveOfferScenario = {
    trade_size_btc: 0.003,
    trade_size_fiat: 144,
    route: { cex: '', settlement: '' },
    premium: { trade_cost_percent: 0, net_percent: 0 },
    profit: { btc: 0, fiat: 0 },
    costs,
    hedgeless_double_collateral: {
      route: { cex: 'binance', settlement: 'Swap_main2lightning' },
      premium: { trade_cost_percent: 1.2, net_percent: hedgelessNetPct },
      profit: { btc: 0.00008, fiat: hedgelessProfitFiat },
      costs,
    },
  };
  return {
    id, exchange: 'robosats', direction: 'bid', payment_methods: ['SEPA'], offer_id: String(id),
    status: { is_live: true, first_seen: '2026-12-04 10:00:00', last_seen: '2026-12-04 10:05:00' },
    pricing: { price_type: 'fixed', fiat_currency: 'EUR', raw_premium_percent: 4.15 },
    analysis: { full_volume: fullVolume },
  };
}

describe('offer filtering', () => {
  it('sorts a copy and leaves the source feed order unchanged', () => {
    const offers = [offer(1, 4, ['SEPA']), offer(2, 2, ['Revolut'])];
    const filtered = applyOfferFilters(offers, {
      ...INITIAL_FILTERS,
      status: '', premiumOnly: false, premiumMin: '', premiumMax: '',
    }, null);
    expect(filtered.map(item => item.id)).toEqual([2, 1]);
    expect(offers.map(item => item.id)).toEqual([1, 2]);
  });

  it('counts each payment method represented by an offer', () => {
    expect(countOffersByPaymentMethod([
      offer(1, 1, ['SEPA', 'Revolut']), offer(2, 2, ['SEPA']),
    ])).toEqual({ SEPA: 2, Revolut: 1 });
  });

  it('applies only the range currently selected by the live range control', () => {
    const offers = [offer(1, -3, ['SEPA'], -25), offer(2, 0, ['Revolut'], 0)];
    const common = {
      ...INITIAL_FILTERS,
      status: '', premiumOnly: false,
      premiumMin: '0', premiumMax: '30', profitMin: '-100', profitMax: '100',
    };

    expect(applyOfferFilters(offers, { ...common, rangeMetric: 'profit' }, null).map(item => item.id)).toEqual([1, 2]);
    expect(applyOfferFilters(offers, { ...common, rangeMetric: 'premium' }, null).map(item => item.id)).toEqual([2]);
  });

  it('prices net premium with the hedgeless variant when the list trades hedgeless', () => {
    const offers = [noHedgeRouteOffer(1, 2.94, 4.23), noHedgeRouteOffer(2, -0.5, -0.72)];
    const netFull = { ...INITIAL_FILTERS, premiumMode: 'net_full' as const, premiumOnly: true };

    // Hedgefull has no route, so every offer's net premium is 0 there.
    expect(applyOfferFilters(offers, netFull, null, { tradeMode: 'hedgefull_single_collateral' })).toEqual([]);
    expect(applyOfferFilters(offers, netFull, null, { tradeMode: 'hedgeless_double_collateral' }).map(item => item.id)).toEqual([1]);
  });

  it('applies the net profit range to the hedgeless variant when trading hedgeless', () => {
    const offers = [noHedgeRouteOffer(1, 2.94, 4.23), noHedgeRouteOffer(2, 1.1, 1.5)];
    const filters = {
      ...INITIAL_FILTERS,
      premiumMode: 'net_full' as const, premiumOnly: true, rangeMetric: 'profit' as const, profitMin: '2', profitMax: '10',
    };

    expect(applyOfferFilters(offers, filters, null, { tradeMode: 'hedgeless_double_collateral' }).map(item => item.id)).toEqual([1]);
  });
  it('net capped prices an offer below the cap at its full size', () => {
    const costs = {} as LiveOfferScenarioCosts;
    const scenario = (fiat: number, netPct: number, profitFiat: number): LiveOfferScenario => ({
      trade_size_btc: fiat / 50000, trade_size_fiat: fiat,
      route: { cex: 'kraken', settlement: '' },
      premium: { trade_cost_percent: 1, net_percent: netPct },
      profit: { btc: profitFiat / 50000, fiat: profitFiat },
      costs,
    });
    const live = { is_live: true, first_seen: '2026-12-07 10:00:00', last_seen: '2026-12-07 10:05:00' };
    const large: Offer = {
      id: 1, exchange: 'bisq', direction: 'bid', payment_methods: ['SEPA'], offer_id: '1', status: live,
      analysis: { full_volume: scenario(2000, 5, 100), capped_volume: { ...scenario(800, 4, 32), cap_fiat: 800 } },
    };
    const small: Offer = {
      id: 2, exchange: 'bisq', direction: 'bid', payment_methods: ['SEPA'], offer_id: '2', status: live,
      analysis: { full_volume: scenario(500, 6, 30) },
    };
    const filtered = applyOfferFilters([large, small], {
      ...INITIAL_FILTERS,
      status: '', premiumOnly: true, premiumMode: 'net_capped',
      rangeMetric: 'profit', profitMin: '20', profitMax: '50',
    }, null);
    expect(filtered.map(item => item.id)).toEqual([1, 2]);

    // An offer whose minimum is above the cap cannot be taken within it.
    const minAboveCap: Offer = {
      ...small, id: 3, offer_id: '3',
      analysis: { full_volume: scenario(1746, 6, 90), capped_volume_executable: false },
    };
    const capped = { ...INITIAL_FILTERS, status: '', premiumOnly: false, premiumMode: 'net_capped' as const };
    expect(applyOfferFilters([large, small, minAboveCap], capped, null).map(item => item.id)).not.toContain(3);
    expect(applyOfferFilters([minAboveCap], { ...capped, premiumMode: 'net_full' }, null).map(item => item.id)).toEqual([3]);
  });
});

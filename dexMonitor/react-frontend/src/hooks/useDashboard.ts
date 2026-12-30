import { useCallback, useDeferredValue, useState } from 'react';
import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiFetch, apiPost } from '../api/client';
import {
  buildAnalyticsBody,
  buildPastOffersSearch,
  type AnalyticsPastRange,
  type MarketRequestParams,
} from '../shared/marketParams';
import { useLatest } from '../shared/queryClient';
import type {
  Offer,
  OHLCData,
  PastOrderStats,
  PastProfitableOrder,
  PastProfitableOrderCompact,
} from '../types';

const CORE_POLL_MS = 5 * 60 * 1000;
const NO_OFFERS: Offer[] = [];
const NO_COMPACT_ORDERS: PastProfitableOrderCompact[] = [];
const NO_ORDERS: PastProfitableOrder[] = [];

export interface DashboardRequest {
  params: MarketRequestParams | null;
  pastRange: AnalyticsPastRange | null;
  /** False while another tab is open: loaded data stays, polling stops, and reopening reloads. */
  active: boolean;
}

interface CoreData {
  pastOffers: Offer[];
  ohlcData: OHLCData;
  lastUpdatedAt: string;
}

interface AnalyticsResponse {
  past_order_stats_all?: PastOrderStats;
  past_order_stats_all_net_capped?: PastOrderStats;
  past_order_stats_all_net_min?: PastOrderStats;
  past_profitable_orders?: PastProfitableOrder[];
  past_profitable_orders_compact?: PastProfitableOrderCompact[];
}

/** Each phase is added when it arrives; both are missing while a load starts. */
interface AnalyticsData {
  fast?: AnalyticsResponse;
  capped?: AnalyticsResponse;
}

export function useDashboard({ params, pastRange, active }: DashboardRequest) {
  const queryClient = useQueryClient();
  const request = active ? params : null;

  const coreKey = ['dashboard-core', params];
  const core = useQuery({
    queryKey: coreKey,
    queryFn: !request ? skipToken : async ({ signal }): Promise<CoreData> => {
      const ohlcSearch = new URLSearchParams({ hours: request.hours, cex: request.cex, fiat: request.fiat });
      const [pastOffers, ohlcData] = await Promise.all([
        apiFetch<Offer[]>(`/api/past_offers?${buildPastOffersSearch(request)}`, { signal }),
        apiFetch<OHLCData>(`/api/ohlc?${ohlcSearch}`, { signal }),
      ]);
      return { pastOffers, ohlcData, lastUpdatedAt: new Date().toISOString() };
    },
    refetchInterval: CORE_POLL_MS,
    structuralSharing: false,
  });
  const coreData = useLatest(core.data);

  const analyticsKey = ['dashboard-analytics', params, pastRange];
  const analytics = useQuery({
    queryKey: analyticsKey,
    queryFn: !request ? skipToken : async ({ signal }): Promise<AnalyticsData> => {
      const load = (sections: string[]) => apiPost<AnalyticsResponse>(
        '/api/dashboard/analytics', buildAnalyticsBody(request, sections, pastRange), { signal }, { retries: 3 },
      );
      queryClient.setQueryData<AnalyticsData>(analyticsKey, {});
      // Sequential, never parallel: the public edge caps concurrent analytics
      // requests globally across all visitors, so a parallel fan-out 429s
      // under any overlap — a second visitor or a second tab. The two phases
      // hold one slot at a time and each still paints on arrival; a failed
      // fast phase skips the capped phase instead of spending another slot.
      const fast = await load(['taker_stats_full', 'taker_orders_full']);
      queryClient.setQueryData<AnalyticsData>(analyticsKey, { fast });
      return { fast, capped: await load(['taker_stats', 'taker_orders']) };
    },
    structuralSharing: false,
  });
  // The previous stats stay on screen until new ones arrive; the order lists do
  // not. The lists are long, so they render without blocking input.
  const stats = useLatest(analytics.data?.fast ? analytics.data : undefined);
  const orders = useDeferredValue(analytics.data);
  const analyticsFailed = analytics.isError && !analytics.isFetching;
  const analyticsPending = params != null && !analyticsFailed;

  // A wider candle window, shown until the next core load replaces it.
  const [extended, setExtended] = useState<{ base?: CoreData; ohlcData: OHLCData } | null>(null);
  const extendOhlc = useCallback(async (hours: number, cex: string, intervalMin: number = 1, fiat: string = 'EUR') => {
    try {
      const ohlcData = await apiFetch<OHLCData>(`/api/ohlc?hours=${hours}&cex=${cex}&fiat=${encodeURIComponent(fiat)}&interval_min=${intervalMin}`);
      setExtended({ base: queryClient.getQueryData<CoreData>(['dashboard-core', params]), ohlcData });
    } catch (e) {
      // No user-facing error — the existing candles remain intact — but keep
      // a trace so transient extend failures are debuggable.
      console.warn('[OHLC] extend failed', e);
    }
  }, [queryClient, params]);

  return {
    pastOffers: coreData?.pastOffers ?? NO_OFFERS,
    ohlcData: (extended && extended.base === coreData ? extended : coreData)?.ohlcData ?? null,
    lastUpdatedAt: coreData?.lastUpdatedAt ?? '',
    loading: coreData == null && (core.isFetching || !core.isError),
    initialLoadComplete: coreData != null,
    pastOrderStats: stats?.fast?.past_order_stats_all ?? null,
    pastOrderStatsNetCapped: stats?.capped?.past_order_stats_all_net_capped ?? null,
    pastOrderStatsNetMin: stats?.capped?.past_order_stats_all_net_min ?? null,
    fastPastProfitableOrders: orders?.fast?.past_profitable_orders_compact ?? NO_COMPACT_ORDERS,
    detailedPastProfitableOrders: orders?.capped?.past_profitable_orders ?? NO_ORDERS,
    analyticsOrdersLoading: analyticsPending && !orders?.fast,
    analyticsCappedLoading: analyticsPending && !orders?.capped,
    error: core.error && !core.isFetching
      ? `Failed to load dashboard data: ${core.error.message}`
      : analytics.error && analyticsFailed ? `Failed to load analytics: ${analytics.error.message}` : null,
    refreshCore: core.refetch,
    extendOhlc,
  };
}

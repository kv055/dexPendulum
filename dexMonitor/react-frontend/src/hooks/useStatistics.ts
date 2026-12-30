import { useQuery, useQueryClient } from '@tanstack/react-query';
import { apiPostWithHeaders } from '../api/client';
import {
  buildStatisticsBody,
  type MarketRequestParams,
  type StatisticsOfferFilters,
} from '../shared/marketParams';
import { useLatest } from '../shared/queryClient';
import type { StatisticsResponse } from '../types';

function statisticsQuery(params: MarketRequestParams, filters: StatisticsOfferFilters, refresh = false) {
  const body = buildStatisticsBody(params, filters);
  return {
    // A changed CEX policy reprices the server's statistics.
    queryKey: ['statistics', params.capabilityRevision, body],
    gcTime: 5 * 60_000,
    queryFn: async ({ signal }: { signal: AbortSignal }) => {
      // The public edge caps concurrent analytics/statistics requests
      // globally, so a busy moment 429s: back off and retry before failing.
      const { data, headers } = await apiPostWithHeaders<StatisticsResponse>(
        '/api/statistics',
        refresh ? { ...body, refresh } : body,
        { signal },
        { retries: 3 },
      );
      return { data, builtAt: headers.get('X-Stats-Built-At') };
    },
  };
}

/** Statistics for the given filters. Revisited filters show their cached result while it reloads. */
export function useStatistics(params: MarketRequestParams, filters: StatisticsOfferFilters) {
  const queryClient = useQueryClient();
  const query = useQuery(statisticsQuery(params, filters));
  const shown = useLatest(query.data);

  return {
    data: shown?.data ?? null,
    builtAt: shown?.builtAt ?? null,
    loading: shown == null && query.isFetching,
    error: query.error && !query.isFetching ? `Failed to load statistics: ${query.error.message}` : null,
    /** Asks the server to rebuild its cached statistics. */
    refresh: async (current: StatisticsOfferFilters) => {
      const rebuild = statisticsQuery(params, current, true);
      await queryClient.cancelQueries({ queryKey: rebuild.queryKey });
      await queryClient.prefetchQuery(rebuild);
    },
  };
}

import { useCallback, useEffect, useReducer, useRef } from 'react';
import { apiPostWithHeaders } from '../api/client';
import {
  buildStatisticsBody,
  type MarketRequestParams,
  type StatisticsOfferFilters,
} from '../shared/marketParams';
import { useAppQueryClient } from '../shared/queryClient';
import type { StatisticsResponse } from '../types';

interface StatisticsState {
  data: StatisticsResponse | null;
  loading: boolean;
  error: string | null;
  cacheState: 'hit' | 'stale' | 'miss' | null;
  builtAt: string | null;
}

interface StatisticsCacheEntry {
  data: StatisticsResponse;
  cacheState: 'hit' | 'stale' | 'miss' | null;
  builtAt: string | null;
}

type StatisticsAction =
  | { type: 'LOAD_START' }
  | { type: 'LOAD_SUCCESS'; data: StatisticsResponse; cacheState: 'hit' | 'stale' | 'miss' | null; builtAt: string | null }
  | { type: 'LOAD_ERROR'; error: string };

const initialState: StatisticsState = {
  data: null,
  loading: false,
  error: null,
  cacheState: null,
  builtAt: null,
};

function statisticsCacheKey(params: MarketRequestParams, filters: StatisticsOfferFilters): string {
  return JSON.stringify(buildStatisticsBody(params, { ...filters, refresh: false }));
}

function reducer(state: StatisticsState, action: StatisticsAction): StatisticsState {
  switch (action.type) {
    case 'LOAD_START':
      return { ...state, loading: state.data == null, error: null };
    case 'LOAD_SUCCESS':
      return {
        ...state,
        data: action.data,
        loading: false,
        error: null,
        cacheState: action.cacheState,
        builtAt: action.builtAt,
      };
    case 'LOAD_ERROR':
      return { ...state, loading: false, error: action.error };
  }
}

export function useStatistics() {
  const queryClient = useAppQueryClient();
  const [state, dispatch] = useReducer(reducer, initialState);
  const requestSeqRef = useRef(0);
  const activeQueryKeyRef = useRef<readonly [string, string] | null>(null);
  const mountedRef = useRef(true);

  const load = useCallback(async (params: MarketRequestParams, filters: StatisticsOfferFilters = {}) => {
    const key = statisticsCacheKey(params, filters);
    const queryKey = ['statistics', key] as const;
    const prevKey = activeQueryKeyRef.current;
    if (prevKey && prevKey[1] !== key) {
      void queryClient.cancelQueries({ queryKey: prevKey });
    }
    activeQueryKeyRef.current = queryKey;
    const seq = ++requestSeqRef.current;

    if (filters.refresh) {
      queryClient.removeQueries({ queryKey, exact: true });
    }
    const cached = queryClient.getQueryData<StatisticsCacheEntry>(queryKey);
    if (cached && !filters.refresh) {
      dispatch({
        type: 'LOAD_SUCCESS',
        data: cached.data,
        cacheState: cached.cacheState,
        builtAt: cached.builtAt,
      });
    } else if (!cached) {
      dispatch({ type: 'LOAD_START' });
    }

    try {
      // TanStack Query deduplicates concurrent loads for the same key and caches
      // completed responses across views.
      const entry = await queryClient.fetchQuery<StatisticsCacheEntry>({
        queryKey,
        staleTime: 0,
        queryFn: async ({ signal }) => {
          // The public edge caps concurrent analytics/statistics requests
          // globally, so a busy moment 429s: back off and retry before failing.
          const { data, headers } = await apiPostWithHeaders<StatisticsResponse>(
            '/api/statistics',
            buildStatisticsBody(params, filters),
            { signal },
            { retries: 3 },
          );
          const rawCacheState = headers.get('X-Stats-Cache');
          const cacheState =
            rawCacheState === 'hit' || rawCacheState === 'stale' || rawCacheState === 'miss'
              ? rawCacheState
              : null;
          return {
            data,
            cacheState,
            builtAt: headers.get('X-Stats-Built-At'),
          };
        },
      });
      if (!mountedRef.current || requestSeqRef.current !== seq) return;
      dispatch({
        type: 'LOAD_SUCCESS',
        data: entry.data,
        cacheState: entry.cacheState,
        builtAt: entry.builtAt,
      });
    } catch (e: unknown) {
      if (!mountedRef.current || requestSeqRef.current !== seq) return;
      if (e instanceof Error && e.name === 'CancelledError') return;
      const message = e instanceof Error ? e.message : String(e);
      dispatch({ type: 'LOAD_ERROR', error: `Failed to load statistics: ${message}` });
    }
  }, [queryClient]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      requestSeqRef.current += 1;
      if (activeQueryKeyRef.current) {
        void queryClient.cancelQueries({ queryKey: activeQueryKeyRef.current });
      }
    };
  }, [queryClient]);

  return { ...state, load };
}

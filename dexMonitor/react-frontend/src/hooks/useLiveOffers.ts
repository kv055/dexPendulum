import { useCallback, useEffect, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, apiFetch, dataOf } from '../api/client';
import { buildLiveOffersSearch, type MarketRequestParams } from '../shared/marketParams';
import { useLatest } from '../shared/queryClient';
import type { Offer } from '../types';

const POLL_INTERVAL_MS = 15_000;
const RECONNECT_DELAY_MS = 5_000;

const EMPTY_COUNTS: Record<string, number> = {};
const NO_OFFERS: Offer[] = [];

export function useLiveFiatRawPremiumCounts() {
  const { data } = useQuery({
    queryKey: ['live-offer-fiat-counts'],
    queryFn: async () => {
      try {
        return (await dataOf(api.GET('/api/live_offers/counts'))).raw_premium ?? {};
      } catch (error) {
        console.error('[LiveOffers] fiat count error', error);
        return {};
      }
    },
    refetchInterval: POLL_INTERVAL_MS,
    refetchIntervalInBackground: false,
  });
  return data ?? EMPTY_COUNTS;
}

/** Live offers from the WebSocket, or polled every 15 s when it cannot be opened. */
export function useLiveOffers() {
  const queryClient = useQueryClient();
  // A new object opens a new connection, even for the same search.
  const [market, setMarket] = useState<{ search: string } | null>(null);
  const [wssConnected, setWssConnected] = useState(false);
  const [polling, setPolling] = useState(false);
  const socketOpenRef = useRef(false);

  const { data, error } = useQuery({
    queryKey: ['live-offers', market?.search],
    queryFn: ({ signal }) => apiFetch<Offer[]>(`/api/live_offers?${market?.search}`, { signal }),
    enabled: polling,
    refetchInterval: POLL_INTERVAL_MS,
    structuralSharing: false,
  });

  useEffect(() => {
    if (!market) return;
    const queryKey = ['live-offers', market.search];
    let disposed = false;
    let socket: WebSocket;
    let reconnectTimer: ReturnType<typeof setTimeout> | undefined;

    const connect = () => {
      let opened = false;
      const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
      socket = new WebSocket(`${protocol}//${window.location.host}/ws/live_offers?${market.search}`);
      socket.onopen = () => {
        if (disposed) return;
        opened = true;
        socketOpenRef.current = true;
        setPolling(false);
        setWssConnected(true);
      };
      socket.onmessage = event => {
        if (disposed) return;
        try {
          queryClient.setQueryData(queryKey, JSON.parse(event.data) as Offer[]);
        } catch (err) {
          console.error('[LiveOffers] parse error', err);
        }
      };
      // A failed connection fires this too, right after its error event.
      socket.onclose = () => {
        if (disposed) return;
        socketOpenRef.current = false;
        setWssConnected(false);
        if (opened) reconnectTimer = setTimeout(connect, RECONNECT_DELAY_MS);
        else setPolling(true);
      };
    };
    connect();

    return () => {
      disposed = true;
      clearTimeout(reconnectTimer);
      socket.close();
      socketOpenRef.current = false;
      setPolling(false);
      setWssConnected(false);
      // A slow poll of this connection must not overwrite newer offers.
      void queryClient.cancelQueries({ queryKey });
    };
  }, [market, queryClient]);

  // Reconnect only when the live-book filter changes. Browser analytics and
  // display preferences never request a new route calculation.
  const refreshForMarket = useCallback((params: MarketRequestParams) => {
    const search = buildLiveOffersSearch(params);
    setMarket(current => (current?.search === search && socketOpenRef.current ? current : { search }));
  }, []);

  return {
    liveOffers: useLatest(data) ?? NO_OFFERS,
    wssConnected,
    pollError: polling && error ? error.message : null,
    refreshForMarket,
  };
}

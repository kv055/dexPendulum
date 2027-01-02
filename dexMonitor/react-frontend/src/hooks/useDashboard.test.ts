import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, waitFor } from '@testing-library/react';
import { renderHook } from '../test/render';
import { useDashboard, type DashboardRequest } from './useDashboard';
import type { MarketRequestParams } from '../shared/marketParams';

const params: MarketRequestParams = {
  hours: '24',
  cex: 'kraken',
  fiat: 'EUR',
  capabilityRevision: 0,
  maxFiatLimit: null,
};

const request: DashboardRequest = { params, pastRange: null, active: true };

function jsonResponse(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

/** Answers the core requests, and the analytics requests one by one from `analytics`. */
function stubFetch(analytics: ReturnType<typeof vi.fn<typeof fetch>>) {
  const core = vi.fn((path: string) => Promise.resolve(jsonResponse(path.startsWith('/api/ohlc') ? { candles: [] } : [])));
  vi.stubGlobal('fetch', vi.fn<typeof fetch>((path, init) => (
    path === '/api/dashboard/analytics' ? analytics(path, init) : core(String(path)))));
  return core;
}

/** Request bodies posted so far, in call order. */
function postedBodies(fetchMock: ReturnType<typeof vi.fn<typeof fetch>>): Record<string, unknown>[] {
  return fetchMock.mock.calls.map(
    (call) => JSON.parse(String(call[1]?.body)) as Record<string, unknown>,
  );
}

const fastBody = {
  past_order_stats_all: { marker: 'fast-stats' },
  past_profitable_orders_compact: [{ marker: 'fast-order' }],
};
const cappedBody = {
  past_order_stats_all_net_capped: { marker: 'capped-stats' },
  past_order_stats_all_net_min: { marker: 'min-stats' },
  past_profitable_orders: [],
};

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('useDashboard analytics', () => {
  it('loads analytics in two sequential phases holding one request at a time', async () => {
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    const first = deferred<Response>();
    const second = deferred<Response>();
    const fetchMock = vi.fn<typeof fetch>()
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise);
    stubFetch(fetchMock);

    const { result } = renderHook(() => useDashboard(request));

    // The capped phase must not start before the fast phase resolves: the
    // public edge caps concurrent analytics requests globally, so parallel
    // phases 429 under any overlap.
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(postedBodies(fetchMock)[0]?.sections).toEqual(['taker_stats_full', 'taker_orders_full']);

    await act(async () => first.resolve(jsonResponse(fastBody)));
    await waitFor(() => expect(result.current.analyticsOrdersLoading).toBe(false));
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(postedBodies(fetchMock)[1]?.sections).toEqual(['taker_stats', 'taker_orders']);

    // Fast results paint while the capped phase is still in flight.
    expect(result.current.pastOrderStats).toMatchObject({ marker: 'fast-stats' });
    expect(result.current.fastPastProfitableOrders).toHaveLength(1);
    expect(result.current.analyticsCappedLoading).toBe(true);

    await act(async () => second.resolve(jsonResponse(cappedBody)));
    await waitFor(() => expect(result.current.analyticsCappedLoading).toBe(false));
    expect(result.current.pastOrderStatsNetCapped).toMatchObject({ marker: 'capped-stats' });
    expect(result.current.pastOrderStatsNetMin).toMatchObject({ marker: 'min-stats' });
    expect(result.current.analyticsCappedLoading).toBe(false);
    expect(result.current.error).toBeNull();
  });

  it('recovers from a transient 429 on the fast phase', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    const fetchMock = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(new Response('', { status: 429 }))
      .mockResolvedValueOnce(jsonResponse(fastBody))
      .mockResolvedValueOnce(jsonResponse(cappedBody));
    stubFetch(fetchMock);

    const { result } = renderHook(() => useDashboard(request));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });

    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(result.current.error).toBeNull();
    expect(result.current.pastOrderStats).toMatchObject({ marker: 'fast-stats' });
    expect(result.current.pastOrderStatsNetCapped).toMatchObject({ marker: 'capped-stats' });
  });

  it('skips the capped phase when the fast phase keeps failing', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValue(new Response('', { status: 429 }));
    stubFetch(fetchMock);

    const { result } = renderHook(() => useDashboard(request));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });

    // Initial attempt plus three retries, all on the fast phase.
    expect(fetchMock).toHaveBeenCalledTimes(4);
    expect(postedBodies(fetchMock).every((body) => body.sections != null
      && (body.sections as string[]).includes('taker_stats_full'))).toBe(true);
    expect(result.current.error).toMatch(/Failed to load analytics/);
    expect(result.current.analyticsCappedLoading).toBe(false);
  });
});

describe('useDashboard core data', () => {
  const idle = () => vi.fn<typeof fetch>(() => new Promise(() => {}));

  it('polls every five minutes while the tab is open and reloads when it is reopened', async () => {
    vi.useFakeTimers();
    const core = stubFetch(idle());
    const { result, rerender } = renderHook((props: DashboardRequest) => useDashboard(props), request);
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(core).toHaveBeenCalledTimes(2);
    expect(result.current.initialLoadComplete).toBe(true);

    await act(() => vi.advanceTimersByTimeAsync(5 * 60_000));
    expect(core).toHaveBeenCalledTimes(4);

    rerender({ ...request, active: false });
    await act(() => vi.advanceTimersByTimeAsync(20 * 60_000));
    expect(core).toHaveBeenCalledTimes(4);
    expect(result.current.initialLoadComplete).toBe(true);

    rerender(request);
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(core).toHaveBeenCalledTimes(6);
  });

  it('reloads after a CEX policy change and keeps the old data when that fails', async () => {
    const core = stubFetch(idle());
    core.mockImplementation(path => Promise.resolve(jsonResponse(path.startsWith('/api/ohlc') ? { candles: [] } : [{ id: 1 }])));
    const { result, rerender } = renderHook((props: DashboardRequest) => useDashboard(props), request);
    await waitFor(() => expect(result.current.pastOffers).toHaveLength(1));

    core.mockImplementation(() => Promise.resolve(new Response('{"error":"db down"}', { status: 500 })));
    rerender({ ...request, params: { ...params, capabilityRevision: 1 } });
    await waitFor(() => expect(result.current.error).toBe('Failed to load dashboard data: db down'));
    expect(result.current.pastOffers).toHaveLength(1);
  });
});

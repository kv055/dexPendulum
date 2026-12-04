import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, renderHook } from '@testing-library/react';
import { useDashboard } from './useDashboard';
import type { MarketRequestParams } from '../shared/marketParams';

const params: MarketRequestParams = {
  hours: '24',
  cex: 'kraken',
  fiat: 'EUR',
  capabilityRevision: 0,
  maxFiatLimit: null,
};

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
    vi.stubGlobal('fetch', fetchMock);

    const { result } = renderHook(() => useDashboard());
    let done: Promise<void> | undefined;
    act(() => {
      done = result.current.loadAnalytics(params);
    });

    // The capped phase must not start before the fast phase resolves: the
    // public edge caps concurrent analytics requests globally, so parallel
    // phases 429 under any overlap.
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(postedBodies(fetchMock)[0]?.sections).toEqual(['taker_stats_full', 'taker_orders_full']);

    await act(async () => {
      first.resolve(jsonResponse(fastBody));
      await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    });
    expect(postedBodies(fetchMock)[1]?.sections).toEqual(['taker_stats', 'taker_orders']);

    // Fast results paint while the capped phase is still in flight.
    expect(result.current.pastOrderStatsAll).toMatchObject({ marker: 'fast-stats' });
    expect(result.current.fastPastProfitableOrders).toHaveLength(1);
    expect(result.current.analyticsCappedLoading).toBe(true);

    await act(async () => {
      second.resolve(jsonResponse(cappedBody));
      await done;
    });
    expect(result.current.pastOrderStatsAllNetCapped).toMatchObject({ marker: 'capped-stats' });
    expect(result.current.pastOrderStatsAllNetMin).toMatchObject({ marker: 'min-stats' });
    expect(result.current.analyticsCappedLoading).toBe(false);
    expect(result.current.analyticsError).toBeNull();
  });

  it('recovers from a transient 429 on the fast phase', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    const fetchMock = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(new Response('', { status: 429 }))
      .mockResolvedValueOnce(jsonResponse(fastBody))
      .mockResolvedValueOnce(jsonResponse(cappedBody));
    vi.stubGlobal('fetch', fetchMock);

    const { result } = renderHook(() => useDashboard());
    let done: Promise<void> | undefined;
    act(() => {
      done = result.current.loadAnalytics(params);
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
      await done;
    });

    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(result.current.analyticsError).toBeNull();
    expect(result.current.pastOrderStatsAll).toMatchObject({ marker: 'fast-stats' });
    expect(result.current.pastOrderStatsAllNetCapped).toMatchObject({ marker: 'capped-stats' });
  });

  it('skips the capped phase when the fast phase keeps failing', async () => {
    vi.useFakeTimers();
    vi.spyOn(console, 'debug').mockImplementation(() => {});
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValue(new Response('', { status: 429 }));
    vi.stubGlobal('fetch', fetchMock);

    const { result } = renderHook(() => useDashboard());
    let done: Promise<void> | undefined;
    act(() => {
      done = result.current.loadAnalytics(params);
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
      await done;
    });

    // Initial attempt plus three retries, all on the fast phase.
    expect(fetchMock).toHaveBeenCalledTimes(4);
    expect(postedBodies(fetchMock).every((body) => body.sections != null
      && (body.sections as string[]).includes('taker_stats_full'))).toBe(true);
    expect(result.current.analyticsError).toMatch(/Failed to load analytics/);
    expect(result.current.analyticsCappedLoading).toBe(false);
  });
});

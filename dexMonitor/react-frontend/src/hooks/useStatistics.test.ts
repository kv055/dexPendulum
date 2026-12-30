import { afterEach, describe, expect, it, vi } from 'vitest';
import { act } from '@testing-library/react';
import { renderHook } from '../test/render';
import { useStatistics } from './useStatistics';
import type { MarketRequestParams } from '../shared/marketParams';

function testParams(fiat: string): MarketRequestParams {
  return { hours: '24', cex: 'kraken', fiat, capabilityRevision: 0, maxFiatLimit: null };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe('useStatistics', () => {
  it('recovers from a transient 429 instead of failing', async () => {
    vi.useFakeTimers();
    const fetchMock = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(new Response('', { status: 429 }))
      .mockResolvedValueOnce(new Response('{"marker":"stats"}', {
        status: 200,
        headers: { 'Content-Type': 'application/json', 'X-Stats-Cache': 'miss' },
      }));
    vi.stubGlobal('fetch', fetchMock);

    const { result } = renderHook(() => useStatistics(testParams('EUR'), {}));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(result.current.error).toBeNull();
    expect(result.current.data).toMatchObject({ marker: 'stats' });
  });

  it('surfaces the error once retries run out', async () => {
    vi.useFakeTimers();
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValue(new Response('', { status: 429 }));
    vi.stubGlobal('fetch', fetchMock);

    const { result } = renderHook(() => useStatistics(testParams('USD'), {}));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });

    expect(fetchMock).toHaveBeenCalledTimes(4);
    expect(result.current.error).toMatch(/Failed to load statistics/);
    expect(result.current.loading).toBe(false);
  });

  it('asks the server to rebuild on refresh and keeps the shown data meanwhile', async () => {
    const answers = ['first', 'rebuilt'];
    const fetchMock = vi.fn<typeof fetch>(() => Promise.resolve(
      new Response(JSON.stringify({ marker: answers.shift() }), { status: 200 }),
    ));
    vi.stubGlobal('fetch', fetchMock);

    const { result } = renderHook(() => useStatistics(testParams('EUR'), {}));
    await vi.waitFor(() => expect(result.current.data).toMatchObject({ marker: 'first' }));
    expect(String(fetchMock.mock.calls[0][1]?.body)).not.toContain('refresh');

    await act(async () => {
      const refreshed = result.current.refresh({});
      expect(result.current.data).toMatchObject({ marker: 'first' });
      await refreshed;
    });
    await vi.waitFor(() => expect(result.current.data).toMatchObject({ marker: 'rebuilt' }));
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ refresh: true });
  });
});

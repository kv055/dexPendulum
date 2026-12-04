import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, renderHook } from '@testing-library/react';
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

    const { result } = renderHook(() => useStatistics());
    let done: Promise<void> | undefined;
    act(() => {
      done = result.current.load(testParams('EUR'));
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
      await done;
    });

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(result.current.error).toBeNull();
    expect(result.current.data).toMatchObject({ marker: 'stats' });
  });

  it('surfaces the error once retries run out', async () => {
    vi.useFakeTimers();
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValue(new Response('', { status: 429 }));
    vi.stubGlobal('fetch', fetchMock);

    const { result } = renderHook(() => useStatistics());
    let done: Promise<void> | undefined;
    act(() => {
      done = result.current.load(testParams('USD'));
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
      await done;
    });

    expect(fetchMock).toHaveBeenCalledTimes(4);
    expect(result.current.error).toMatch(/Failed to load statistics/);
    expect(result.current.loading).toBe(false);
  });
});

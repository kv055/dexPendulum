import { act } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { renderHook } from '../test/render';
import type { MarketRequestParams } from '../shared/marketParams';
import { useLiveOffers } from './useLiveOffers';

const params: MarketRequestParams = { hours: '24', cex: 'kraken', fiat: 'EUR', capabilityRevision: 0, maxFiatLimit: null };

class FakeSocket {
  static opened: FakeSocket[] = [];
  onopen?: () => void;
  onclose?: () => void;
  onmessage?: (event: { data: string }) => void;
  close = vi.fn();
  readonly url: string;
  constructor(url: string) {
    this.url = url;
    FakeSocket.opened.push(this);
  }
}

const latest = () => FakeSocket.opened.at(-1)!;
const tick = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

beforeEach(() => {
  vi.useFakeTimers();
  FakeSocket.opened = [];
  vi.stubGlobal('WebSocket', FakeSocket);
});
afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe('useLiveOffers', () => {
  it('polls every 15 seconds when the WebSocket cannot be opened', async () => {
    const fetchMock = vi.fn<typeof fetch>(() => Promise.resolve(new Response('[{"id":1}]', { status: 200 })));
    vi.stubGlobal('fetch', fetchMock);
    const { result, unmount } = renderHook(() => useLiveOffers());
    act(() => result.current.refreshForMarket(params));
    act(() => latest().onclose?.());
    await tick(0);
    expect(result.current.liveOffers).toEqual([{ id: 1 }]);
    expect(result.current.wssConnected).toBe(false);

    await tick(15_000);
    expect(fetchMock).toHaveBeenCalledTimes(2);

    fetchMock.mockImplementation(() => Promise.resolve(new Response('', { status: 503 })));
    await tick(15_000);
    await tick(1);
    expect(result.current.pollError).toMatch(/HTTP 503/);
    expect(result.current.liveOffers).toEqual([{ id: 1 }]);

    unmount();
    await tick(60_000);
    expect(fetchMock).toHaveBeenCalledTimes(3);
  });

  it('streams without polling, and reconnects five seconds after a drop', async () => {
    const fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', fetchMock);
    const { result } = renderHook(() => useLiveOffers());
    act(() => result.current.refreshForMarket(params));
    act(() => latest().onopen?.());
    act(() => latest().onmessage?.({ data: '[{"id":2}]' }));
    await tick(30_000);
    expect(result.current.liveOffers).toEqual([{ id: 2 }]);
    expect(result.current.wssConnected).toBe(true);
    expect(fetchMock).not.toHaveBeenCalled();

    // Reopening the tab with the same filter keeps the connection.
    act(() => result.current.refreshForMarket({ ...params }));
    expect(FakeSocket.opened).toHaveLength(1);

    act(() => latest().onclose?.());
    expect(result.current.wssConnected).toBe(false);
    await tick(5_000);
    expect(FakeSocket.opened).toHaveLength(2);
  });

  it('keeps the shown offers while a new filter connects, and ignores the old connection', async () => {
    const { result } = renderHook(() => useLiveOffers());
    act(() => result.current.refreshForMarket(params));
    act(() => latest().onopen?.());
    act(() => latest().onmessage?.({ data: '[{"id":3}]' }));
    await tick(0);
    const old = latest();

    act(() => result.current.refreshForMarket({ ...params, fiat: 'USD' }));
    expect(old.close).toHaveBeenCalled();
    expect(latest().url).toContain('fiat=USD');
    act(() => old.onmessage?.({ data: '[{"id":4}]' }));
    await tick(0);
    expect(result.current.liveOffers).toEqual([{ id: 3 }]);
  });
});

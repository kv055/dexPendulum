import { act, waitFor } from '@testing-library/react';
import { useMutation, useQuery } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { renderHook } from '../test/render';
import { useAction } from './queryClient';

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('query client defaults', () => {
  it('never retries a failed mutation', async () => {
    vi.useFakeTimers();
    const send = vi.fn().mockRejectedValue(new Error('timeout'));
    const { result } = renderHook(() => useMutation({ mutationFn: send }));
    act(() => result.current.mutate());
    await act(() => vi.advanceTimersByTimeAsync(10 * 60_000));
    expect(send).toHaveBeenCalledTimes(1);
    expect(result.current.isError).toBe(true);
  });

  it('fails a mutation made offline instead of sending it when the network returns', async () => {
    vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(false);
    window.dispatchEvent(new Event('offline'));
    const send = vi.fn().mockRejectedValue(new Error('offline'));
    const { result } = renderHook(() => useMutation({ mutationFn: send }));
    act(() => result.current.mutate());
    await waitFor(() => expect(result.current.isError).toBe(true));
    act(() => { window.dispatchEvent(new Event('online')); });
    expect(send).toHaveBeenCalledTimes(1);
  });

  it('forgets the data of a closed view', async () => {
    const { queryClient, unmount, result } = renderHook(() => useQuery({ queryKey: ['a'], queryFn: () => 'data' }));
    await waitFor(() => expect(result.current.data).toBe('data'));
    unmount();
    await waitFor(() => expect(queryClient.getQueryCache().getAll()).toHaveLength(0));
  });
});

describe('useAction', () => {
  it('sends an action once when it is triggered twice before the busy state renders', async () => {
    let finish!: () => void;
    const send = vi.fn(() => new Promise<void>(resolve => { finish = resolve; }));
    const { result } = renderHook(() => useAction());
    act(() => {
      result.current.run(send);
      result.current.run(send);
    });
    await waitFor(() => expect(result.current.busy).toBe(true));
    expect(send).toHaveBeenCalledTimes(1);

    await act(async () => finish());
    await waitFor(() => expect(result.current.busy).toBe(false));
    act(() => result.current.run(send));
    await waitFor(() => expect(send).toHaveBeenCalledTimes(2));
  });

  it('reports a failure and allows another attempt', async () => {
    const send = vi.fn().mockRejectedValueOnce(new Error('rejected')).mockResolvedValue(undefined);
    const { result } = renderHook(() => useAction());
    act(() => result.current.run(send));
    await waitFor(() => expect(result.current.error?.message).toBe('rejected'));
    expect(send).toHaveBeenCalledTimes(1);
    act(() => result.current.run(send));
    await waitFor(() => expect(result.current.error).toBeNull());
    expect(send).toHaveBeenCalledTimes(2);
  });

  it('keeps secrets out of the caches', async () => {
    const reveal = vi.fn().mockResolvedValue({ password: 'hunter2' });
    const { result, queryClient } = renderHook(() => useAction());
    act(() => result.current.run(async () => reveal({ passphrase: 'open sesame' })));
    await waitFor(() => expect(reveal).toHaveBeenCalled());
    const cached = JSON.stringify([
      queryClient.getMutationCache().getAll().map(mutation => mutation.state),
      queryClient.getQueryCache().getAll().map(query => query.state),
    ]);
    expect(cached).not.toMatch(/hunter2|open sesame/);
  });
});

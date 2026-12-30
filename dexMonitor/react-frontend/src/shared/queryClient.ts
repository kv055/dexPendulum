import { useCallback, useRef, useState } from 'react';
import { QueryClient, useMutation, type QueryFunctionContext } from '@tanstack/react-query';

/**
 * Query defaults for a dashboard that controls real money:
 * - nothing is retried on its own; `client.ts` has an opt-in retry for 429s only
 * - `networkMode: 'always'`: a request made offline fails at once. The library
 *   default would hold a mutation back and send it when the network returns.
 * - polls keep running in a background tab
 * - `gcTime: 0`: a closed view forgets its data, submitted inputs included
 */
export function createQueryClient(): QueryClient {
  return new QueryClient({
    defaultOptions: {
      queries: {
        retry: false,
        networkMode: 'always',
        gcTime: 0,
        refetchOnWindowFocus: false,
        refetchOnReconnect: false,
        refetchIntervalInBackground: true,
      },
      mutations: { retry: 0, networkMode: 'always', gcTime: 0 },
    },
  });
}

export const appQueryClient = createQueryClient();

type ActionKey = string | number;

/**
 * Runs an operator action and tracks its busy and error state. The action is a
 * closure that handles its own result, so neither its inputs nor its result
 * (passwords, seeds, API keys) reach the mutation cache.
 *
 * `key` tells several buttons apart. An action whose key is still running is
 * ignored: the busy state renders a moment later, and until then a double
 * click must not send an order twice.
 */
export function useAction() {
  const running = useRef(new Set<ActionKey>());
  const { mutate, isPending, variables, error, reset } = useMutation({
    mutationFn: async ({ action }: { action: () => Promise<unknown>; key: ActionKey }) => { await action(); },
    onSettled: (_data, _error, { key }) => { running.current.delete(key); },
  });
  const run = useCallback((action: () => Promise<unknown>, key: ActionKey = '') => {
    if (running.current.has(key)) return;
    running.current.add(key);
    mutate({ action, key });
  }, [mutate]);
  return { run, busy: isPending, busyKey: isPending ? variables.key : null, error, reset };
}

/** Keeps showing the previous data while a changed request loads, and after it failed. */
export function useLatest<T>(data: T | undefined): T | undefined {
  const [latest, setLatest] = useState(data);
  if (data !== undefined && data !== latest) setLatest(data);
  return data !== undefined ? data : latest;
}

/** A query function that sends its request after `ms`, and not at all when the key changed before that. */
export function debounced<T>(ms: number, request: () => Promise<T>) {
  return async ({ signal }: QueryFunctionContext) => {
    await new Promise<void>((resolve, reject) => {
      const timer = setTimeout(resolve, ms);
      signal.addEventListener('abort', () => { clearTimeout(timer); reject(signal.reason); }, { once: true });
    });
    return request();
  };
}

import { useContext } from 'react';
import { QueryClient, QueryClientContext } from '@tanstack/react-query';

export const appQueryClient = new QueryClient({
  defaultOptions: {
    queries: {
      retry: false,
      refetchOnWindowFocus: false,
    },
  },
});

/**
 * Returns the nearest QueryClientProvider's client, falling back to the shared
 * appQueryClient when hooks are rendered standalone (e.g. in unit tests).
 */
export function useAppQueryClient(): QueryClient {
  return useContext(QueryClientContext) ?? appQueryClient;
}

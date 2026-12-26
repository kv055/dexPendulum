import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { WithdrawalTrackResult } from '../types';
import { cexWithdrawalTrack } from '../api/execution';
import { useAppQueryClient } from '../shared/queryClient';

const POLL_INTERVAL_MS = 5_000;

const TERMINAL_CEX_STATUSES = new Set(['cancelled', 'rejected', 'failed']);

function isTrackingComplete(track: WithdrawalTrackResult): boolean {
  if (TERMINAL_CEX_STATUSES.has(track.cex_status)) {
    return true;
  }
  if (track.mempool?.confirmed && (track.mempool.confirmations ?? 0) >= 1) {
    return true;
  }
  return false;
}

// useWithdrawalTrack polls CEX withdrawal status (and mempool data when a tx hash
// is available) while the Wallet tab is active and a withdrawal id is known.
export function useWithdrawalTrack(
  active: boolean,
  provider: string | null | undefined,
  withdrawalId: string | null | undefined,
  clientRequestId?: string | null,
): {
  track: WithdrawalTrackResult | null;
  loading: boolean;
  error: string | null;
} {
  const queryClient = useAppQueryClient();
  const enabled = Boolean(active && provider && withdrawalId);

  const query = useQuery<WithdrawalTrackResult, Error>(
    {
      queryKey: ['withdrawal-track', provider ?? '', withdrawalId ?? '', clientRequestId ?? ''],
      queryFn: () => cexWithdrawalTrack(provider!, withdrawalId!, clientRequestId ?? undefined),
      enabled,
      refetchInterval: q => (q.state.data && isTrackingComplete(q.state.data) ? false : POLL_INTERVAL_MS),
      retry: false,
      refetchOnWindowFocus: false,
    },
    queryClient,
  );

  return useMemo(() => {
    if (!enabled) {
      return { track: null, loading: false, error: null };
    }
    return {
      track: query.data ?? null,
      loading: query.isFetching,
      error: query.error ? query.error.message : null,
    };
  }, [enabled, query.data, query.isFetching, query.error]);
}

import { useCallback, useMemo, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  CEXPermissionsContext,
  type CEXPermissionExchange,
  type CEXPolicy,
} from '../hooks/useCEXPermissions';
import { apiFetch } from '../api/client';

const QUERY_KEY = ['cex-permissions'];
const NO_EXCHANGES: CEXPermissionExchange[] = [];

export function CEXPermissionsProvider({ children }: { children: ReactNode }) {
  const queryClient = useQueryClient();
  const {
    data: exchanges = NO_EXCHANGES,
    // Changes with every load and every saved policy, so routes get priced again.
    dataUpdatedAt: revision,
    isFetching: loading,
    error: loadError,
    refetch,
  } = useQuery({
    queryKey: QUERY_KEY,
    queryFn: async () => (await apiFetch<{ exchanges?: CEXPermissionExchange[] }>('/api/cex_permissions')).exchanges ?? [],
  });
  const { mutateAsync, isPending, variables, error: updateError, reset } = useMutation({
    mutationFn: ({ exchange, policy }: { exchange: string; policy: CEXPolicy }) =>
      apiFetch<CEXPermissionExchange>(`/api/cex_permissions/${encodeURIComponent(exchange)}`, {
        method: 'PUT',
        body: JSON.stringify({
          spot_enabled: policy.spot_enabled,
          hedge_enabled: policy.hedge_enabled,
          hedge_instrument: policy.hedge_instrument,
        }),
      }),
    onSuccess: (updated, { exchange }) => {
      queryClient.setQueryData<CEXPermissionExchange[]>(QUERY_KEY, current =>
        current?.map(item => item.exchange === exchange ? updated : item));
    },
  });

  const reload = useCallback(() => {
    reset();
    void refetch();
  }, [reset, refetch]);
  const updatePolicy = useCallback(async (exchange: string, policy: CEXPolicy) => {
    await mutateAsync({ exchange, policy });
  }, [mutateAsync]);

  const error = loading || isPending ? null : (updateError ?? loadError)?.message ?? null;
  const updating = isPending ? variables.exchange : null;
  const value = useMemo(() => ({
    exchanges,
    loading,
    ready: !loading && error == null,
    error,
    revision,
    updating,
    updatePolicy,
    reload,
  }), [exchanges, loading, error, revision, updating, updatePolicy, reload]);

  return <CEXPermissionsContext.Provider value={value}>{children}</CEXPermissionsContext.Provider>;
}

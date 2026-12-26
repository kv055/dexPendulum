import { useQuery } from '@tanstack/react-query';
import { apiFetch } from '../api/client';
import { useAppQueryClient } from '../shared/queryClient';
import type { PaymentMethodGroup } from '../types';

// While the server-side cache is still empty (it self-populates a few seconds
// after boot), re-poll on this interval so a client that loaded during the boot
// window recovers without a manual reload.
const EMPTY_POLL_MS = 10_000;
const EMPTY_GROUPS: PaymentMethodGroup[] = [];

export function usePaymentMethodGroups(): { groups: PaymentMethodGroup[]; loading: boolean } {
  const queryClient = useAppQueryClient();
  const query = useQuery<PaymentMethodGroup[]>(
    {
      queryKey: ['payment-method-groups'],
      queryFn: async () => {
        try {
          const data = await apiFetch<{ groups: PaymentMethodGroup[] }>('/api/payment_method_groups');
          return data.groups ?? [];
        } catch (err) {
          console.error('Failed to load payment method groups:', err);
          throw err;
        }
      },
      refetchInterval: q => ((q.state.data?.length ?? 0) === 0 ? EMPTY_POLL_MS : false),
      retry: false,
      refetchOnWindowFocus: false,
    },
    queryClient,
  );

  return {
    groups: query.data ?? EMPTY_GROUPS,
    loading: query.isPending,
  };
}

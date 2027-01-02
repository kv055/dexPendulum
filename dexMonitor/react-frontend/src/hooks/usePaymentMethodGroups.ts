import { useQuery } from '@tanstack/react-query';
import { apiFetch } from '../api/client';
import type { PaymentMethodGroup } from '../types';

// While the server-side cache is still empty (it self-populates a few seconds
// after boot), re-poll on this interval so a client that loaded during the boot
// window recovers without a manual reload.
const EMPTY_POLL_MS = 10_000;
const EMPTY_GROUPS: PaymentMethodGroup[] = [];

export function usePaymentMethodGroups(): PaymentMethodGroup[] {
  const { data } = useQuery({
    queryKey: ['payment-method-groups'],
    queryFn: async () => (await apiFetch<{ groups?: PaymentMethodGroup[] }>('/api/payment_method_groups')).groups ?? [],
    refetchInterval: q => ((q.state.data?.length ?? 0) === 0 ? EMPTY_POLL_MS : false),
    refetchIntervalInBackground: false,
  });
  return data ?? EMPTY_GROUPS;
}

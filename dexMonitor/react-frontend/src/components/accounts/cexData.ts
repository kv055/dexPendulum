import type { UseQueryResult } from '@tanstack/react-query';
import { errorMessage } from '../../api/client';
import { useOptionalCEXPermissions } from '../../hooks/useCEXPermissions';
import type { TradingAccount } from '../../types';

export interface CexData<T> {
  loading: boolean;
  error: string | null;
  data: T | undefined;
  reload: () => void;
}

/** What to show of a CEX request. A failed reload hides the outdated value. */
export function cexData<T>({ data, error, isFetching, refetch }: UseQueryResult<T>): CexData<T> {
  return {
    loading: isFetching,
    error: error && !isFetching ? errorMessage(error, 'Failed to load CEX data') : null,
    data: error ? undefined : data,
    reload: () => { void refetch(); },
  };
}

/** The permission entry of the exchange behind a CEX account. */
export function useAccountExchange(account: TradingAccount) {
  const permissions = useOptionalCEXPermissions();
  const exchange = permissions?.exchanges.find(item =>
    item.account_id === account.id || item.exchange.trim().toLowerCase() === account.provider.trim().toLowerCase(),
  );
  return { permissions, exchange };
}

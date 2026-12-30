import { queryOptions } from '@tanstack/react-query';
import { fetchCexDepositAddresses, fetchLNDChannelPresets, fetchLNDWalletStatus, fetchPaymentMethods, fetchTradingAccounts } from '../utils/api';

/** Data that more than one view reads. Same key, so an edit in one view shows up in the others. */
export const paymentMethodsQuery = queryOptions({
  queryKey: ['payment-methods'],
  queryFn: async () => (await fetchPaymentMethods()).payment_methods,
});

export const tradingAccountsQuery = queryOptions({
  queryKey: ['trading-accounts'],
  queryFn: () => fetchTradingAccounts(),
});

export const lndWalletQuery = queryOptions({
  queryKey: ['lnd-wallet'],
  queryFn: async () => {
    const wallet = await fetchLNDWalletStatus();
    // The server sends null for an empty list.
    return { ...wallet, channels: wallet.channels ?? [], pending_channels: wallet.pending_channels ?? [], addresses: wallet.addresses ?? [] };
  },
});

export const lndChannelPresetsQuery = queryOptions({
  queryKey: ['lnd-channel-presets'],
  queryFn: async () => (await fetchLNDChannelPresets()).presets ?? [],
});

export const cexDepositAddressesQuery = (accountId: number) => queryOptions({
  queryKey: ['cex-deposit-addresses', accountId],
  queryFn: () => fetchCexDepositAddresses(accountId),
});

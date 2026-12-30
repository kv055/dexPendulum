import {
  isBisq1Provider,
  isBisq2Provider,
  isBisqProvider,
  isLndWalletProvider,
  isLocalWalletProvider,
  isPaymentCategory,
  providerLabel,
  showDexIdentitySections,
} from '../../features/trading/providerRegistry';
import type { PaymentMethodRow, ServiceVersions, TradingAccount } from '../../types';
import { apiKeyFormProfile, isBankAccount } from './accountFormat';

/** What the list and the detail view both show about an account. */
export function summarizeAccount(account: TradingAccount, catalog: PaymentMethodRow[]) {
  const badges: string[] = [];
  const isPayment = isPaymentCategory(account.category || 'Uncategorized');
  const storesSeedsAndKeys = !isBankAccount(account) && account.category !== 'Fiat Transmitter';
  const count = (items: unknown[], label: string) => {
    if (items.length > 0) badges.push(`${items.length} ${label}`);
  };
  if (showDexIdentitySections(account.provider)) {
    count(account.totp_secrets, 'TOTP');
    count(account.passkey_credentials, 'Passkeys');
    if (storesSeedsAndKeys) count(account.seeds, 'Seeds');
  }
  if (storesSeedsAndKeys && !isLocalWalletProvider(account.provider)) {
    count(account.api_keys, apiKeyFormProfile(account.provider).countLabel);
  }
  if (isBisqProvider(account.provider) && account.account_file_backup) badges.push('Account file');
  if (isLndWalletProvider(account.provider) && (account.password || account.seeds[0] || account.lnd_channel_backup)) badges.push('Backup');
  count(account.bank_accounts, 'Bank accounts');

  /** At least one payment method links to this account. */
  const linked = catalog.some(row => row.account_id === account.id);
  return {
    name: providerLabel(account.provider),
    category: account.category || 'Uncategorized',
    badges,
    linked,
    isPayment,
    /** Only linked payment accounts may be active; unlinked ones display as inactive. */
    active: account.is_active && (!isPayment || linked),
  };
}

export type AccountSummary = ReturnType<typeof summarizeAccount>;

/** The version of the service behind the account, or undefined for accounts without one. */
export function serviceOf({ provider }: TradingAccount, versions: ServiceVersions | null) {
  if (isBisq1Provider(provider)) return { label: 'Bisq 1', version: versions?.bisq1 };
  if (isBisq2Provider(provider)) return { label: 'Bisq 2', version: versions?.bisq2 };
  if (isLndWalletProvider(provider)) return { label: 'LND', version: versions?.lnd };
  return undefined;
}

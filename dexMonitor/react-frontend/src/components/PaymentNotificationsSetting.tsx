import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { errorMessage } from '../api/client';
import { useConfirm } from '../shared/useConfirm';
import { fetchPreTradeSettings, updatePreTradeSettings, type PreTradeSettings } from '../utils/api';

const QUERY_KEY = ['pre-trade-settings'];

/**
 * Taker Controller switch "Require payment notifications before trading".
 * On (default): the pre-trade "Payment notification channels" check blocks
 * trading when the fiat-controller cannot see payments. Off: that check is
 * reported as skipped (amber) and fiat arrival is confirmed manually from the
 * transactions log.
 */
export function PaymentNotificationsSetting() {
  const queryClient = useQueryClient();
  const { confirm, confirmDialog } = useConfirm();
  const { data, error: loadError } = useQuery({ queryKey: QUERY_KEY, queryFn: () => fetchPreTradeSettings() });
  const { mutate, isPending: saving, error: saveError } = useMutation({
    mutationFn: (next: PreTradeSettings) => updatePreTradeSettings(next),
    onSuccess: saved => queryClient.setQueryData(QUERY_KEY, saved),
  });
  const required = data?.require_payment_notifications ?? null;
  const error = saveError ?? loadError;

  const toggle = async () => {
    if (required === null || saving) return;
    const next = !required;
    if (!next && !await confirm(
      'Trade without payment notifications?\n\nThe Payment notification channels check will no longer block trades. '
      + 'If no notification arrives, you must check your payment account yourself and confirm "Fiat received" in the transactions log before BTC is released.',
    )) return;
    mutate({ require_payment_notifications: next });
  };

  return (
    <section aria-labelledby="payment-notifications-heading" className="liquidity-settings-card lw-panel">
      {confirmDialog}
      <div className="lt-header">
        <div className="min-w-0">
          <h4 id="payment-notifications-heading" className="lw-panel__title">Require payment notifications before trading</h4>
          <p className="lw-panel__desc">
            When on, trades are blocked while the Fiat Controller cannot see incoming payments.
            When off, that check only warns and you confirm fiat arrival manually in the transactions log.
          </p>
        </div>
        <label className="inline-flex items-center gap-2 shrink-0 text-[0.75rem] cursor-pointer">
          <input
            type="checkbox"
            role="switch"
            aria-label="Require payment notifications before trading"
            checked={required ?? true}
            disabled={required === null || saving}
            onChange={() => void toggle()}
          />
          <span className={required === false ? 'text-amber-500' : 'text-text'}>
            {required === null ? 'Loading…' : required ? 'On' : 'Off'}
          </span>
        </label>
      </div>
      {required === false && (
        <div className="lt-feedback text-amber-500" role="status">
          Payment notifications are not required: the notification check is skipped, so confirm fiat manually before release.
        </div>
      )}
      {error && <div className="lt-feedback text-red" aria-live="polite">{errorMessage(error)}</div>}
    </section>
  );
}

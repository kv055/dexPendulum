import { useEffect, useState } from 'react';
import { errorMessage } from '../api/client';
import { fetchPreTradeSettings, updatePreTradeSettings } from '../utils/api';

/**
 * Taker Controller switch "Require payment notifications before trading".
 * On (default): the pre-trade "Payment notification channels" check blocks
 * trading when the fiat-controller cannot see payments. Off: that check is
 * reported as skipped (amber) and fiat arrival is confirmed manually from the
 * transactions log.
 */
export function PaymentNotificationsSetting() {
  const [required, setRequired] = useState<boolean | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let active = true;
    fetchPreTradeSettings()
      .then(settings => { if (active) setRequired(settings.require_payment_notifications); })
      .catch(err => { if (active) setError(errorMessage(err, 'Could not load the pre-trade settings.')); });
    return () => { active = false; };
  }, []);

  const toggle = async () => {
    if (required === null || saving) return;
    const next = !required;
    if (!next && !window.confirm(
      'Trade without payment notifications?\n\nThe Payment notification channels check will no longer block trades. '
      + 'If no notification arrives, you must check your payment account yourself and confirm "Fiat received" in the transactions log before BTC is released.',
    )) return;
    setSaving(true);
    setError(null);
    try {
      const saved = await updatePreTradeSettings({ require_payment_notifications: next });
      setRequired(saved.require_payment_notifications);
    } catch (err) {
      setError(errorMessage(err, 'Could not save the setting.'));
    } finally {
      setSaving(false);
    }
  };

  return (
    <section aria-labelledby="payment-notifications-heading" className="liquidity-settings-card lw-panel">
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
      {error && <div className="lt-feedback text-red" aria-live="polite">{error}</div>}
    </section>
  );
}

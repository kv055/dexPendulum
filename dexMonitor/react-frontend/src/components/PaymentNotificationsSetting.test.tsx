import { cleanup, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { render } from '../test/render';
import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('../utils/api', () => ({
  fetchPreTradeSettings: vi.fn().mockResolvedValue({ require_payment_notifications: true }),
  updatePreTradeSettings: vi.fn().mockResolvedValue({ require_payment_notifications: false }),
}));

import { PaymentNotificationsSetting } from './PaymentNotificationsSetting';
import { updatePreTradeSettings } from '../utils/api';

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('PaymentNotificationsSetting', () => {
  async function askToTurnOff() {
    const user = userEvent.setup();
    render(<PaymentNotificationsSetting />);
    const toggle = await screen.findByRole('switch', { name: 'Require payment notifications before trading' });
    await waitFor(() => expect(toggle).toHaveProperty('disabled', false));
    expect(toggle).toHaveProperty('checked', true);
    await user.click(toggle);
    const dialog = await screen.findByRole('alertdialog');
    expect(dialog.textContent).toContain('Trade without payment notifications?');
    expect(updatePreTradeSettings).not.toHaveBeenCalled();
    return user;
  }

  it('turns the requirement off after confirmation and warns', async () => {
    const user = await askToTurnOff();
    await user.click(screen.getByRole('button', { name: 'OK' }));
    await waitFor(() => expect(updatePreTradeSettings).toHaveBeenCalledWith({ require_payment_notifications: false }));
    expect(await screen.findByRole('status')).toBeTruthy();
  });

  it.each(['Cancel', 'Escape'])('keeps the requirement on after %s', async way => {
    const user = await askToTurnOff();
    if (way === 'Escape') await user.keyboard('{Escape}');
    else await user.click(screen.getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(updatePreTradeSettings).not.toHaveBeenCalled();
    expect(screen.getByRole('switch')).toHaveProperty('checked', true);
  });
});

import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('../utils/api', () => ({
  fetchPreTradeSettings: vi.fn().mockResolvedValue({ require_payment_notifications: true }),
  updatePreTradeSettings: vi.fn().mockResolvedValue({ require_payment_notifications: false }),
}));

import { PaymentNotificationsSetting } from './PaymentNotificationsSetting';
import { updatePreTradeSettings } from '../utils/api';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe('PaymentNotificationsSetting', () => {
  it('turns the requirement off after confirmation and warns', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    const user = userEvent.setup();
    render(<PaymentNotificationsSetting />);
    const toggle = await screen.findByRole('switch', { name: 'Require payment notifications before trading' });
    await waitFor(() => expect(toggle).toHaveProperty('disabled', false));
    expect(toggle).toHaveProperty('checked', true);
    await user.click(toggle);
    await waitFor(() => expect(updatePreTradeSettings).toHaveBeenCalledWith({ require_payment_notifications: false }));
    expect(await screen.findByRole('status')).toBeTruthy();
  });
});

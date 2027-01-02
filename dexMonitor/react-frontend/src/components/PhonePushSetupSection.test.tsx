import { cleanup, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { render } from '../test/render';
import { PhonePushSetupSection } from './PhonePushSetupSection';

vi.mock('../api/communication', () => ({
  fetchPhonePushSetup: async () => ({
    notify_url: 'https://example.test/notify',
    heartbeat_url: 'https://example.test/heartbeat',
    max_age_seconds: 900,
    callback_history: [],
    payment_methods: [],
  }),
  revealPhonePushSecrets: vi.fn(),
}));

vi.mock('./LocalQrCode', () => ({
  LocalQrCode: ({ value }: { value: string }) => <pre data-testid="qr">{value}</pre>,
}));

afterEach(cleanup);

it('gives the documented MacroDroid notification ID in the manual guide and the payment QR instructions', async () => {
  render(<PhonePushSetupSection />);
  const panel = await screen.findByRole('tabpanel', { name: 'MacroDroid' });
  const guide = within(panel).getByRole('list');
  const [payment, heartbeat] = (within(panel).getByTestId('qr').textContent ?? '').split('PHONE HEARTBEAT MACRO');
  for (const instructions of [guide.textContent, payment]) {
    expect(instructions).toContain('X-Event-ID');
    // Unknown Magic Text is sent literally, giving every payment the same ID.
    expect(instructions).toContain('{not_app_package}-{not_timestamp}');
    expect(instructions).toMatch(/reuse.*retr/is);
  }
  expect(heartbeat).not.toContain('X-Event-ID');
});

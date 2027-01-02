import { afterEach, describe, expect, expectTypeOf, it, vi } from 'vitest';
import type { components } from '../generated/monitor-api';
import { fetchCexDepositAddresses, fetchCexSpotTrades, fetchCexWithdrawalAddresses, updatePreTradeSettings } from '../utils/api';
import { api, ApiError, dataOf } from './client';

type Schemas = components['schemas'];

const respond = (body: string, status = 200) => {
  const fetchMock = vi.fn().mockResolvedValue(new Response(body, { status, headers: { 'Content-Type': 'application/json' } }));
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
};

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('requests typed by the OpenAPI specs', () => {
  it('derives the CEX list types from the array schemas', () => {
    expectTypeOf<ReturnType<typeof fetchCexDepositAddresses>>().resolves.toExtend<Schemas['CexDepositAddress'][]>();
    expectTypeOf<ReturnType<typeof fetchCexWithdrawalAddresses>>().resolves.toExtend<Schemas['CexWithdrawalAddress'][]>();
    expectTypeOf<ReturnType<typeof fetchCexSpotTrades>>().resolves.toExtend<Schemas['CexSpotTrade'][]>();
    // Not weakened to `unknown` by the schemas' index signature.
    expectTypeOf<Awaited<ReturnType<typeof fetchCexDepositAddresses>>[number]['address']>().toEqualTypeOf<string>();
  });

  it('fills in the path, sends JSON to this origin and returns the body', async () => {
    const fetchMock = respond('{"require_payment_notifications":true}');
    await expect(updatePreTradeSettings({ require_payment_notifications: true })).resolves.toEqual({ require_payment_notifications: true });
    const [request] = fetchMock.mock.calls[0] as [Request];
    expect(request.url).toBe(`${window.location.origin}/api/taker-controller/pre-trade-settings`);
    expect(request.method).toBe('PUT');
    expect(request.credentials).toBe('same-origin');
    expect(request.headers.get('Content-Type')).toBe('application/json');
    await expect(request.text()).resolves.toBe('{"require_payment_notifications":true}');

    const listMock = respond('[]');
    await fetchCexSpotTrades(33);
    expect((listMock.mock.calls[0] as [Request])[0].url).toBe(`${window.location.origin}/api/trading/accounts/33/cex/spot-trades`);
  });

  it('throws the same ApiError as every other request, once and without a retry', async () => {
    const unauthorized = vi.fn();
    window.addEventListener('auth:unauthorized', unauthorized);
    const accept = () => dataOf(api.POST('/api/taker-controller/bisq/execution/accept', { body: { quote_id: 'q', idempotency_key: 'k' } })).catch((error: unknown) => error);

    const failed = respond('{"error":"Opening the hedge failed.","code":"hedge_failed","leg":"hedge"}', 502);
    const error = await accept();
    expect(error).toBeInstanceOf(ApiError);
    expect(error).toMatchObject({ message: 'Opening the hedge failed.', status: 502, code: 'hedge_failed', leg: 'hedge' });
    expect(failed).toHaveBeenCalledTimes(1);
    expect(unauthorized).not.toHaveBeenCalled();

    respond('{"error":"Session expired"}', 401);
    expect(await accept()).toMatchObject({ message: 'Session expired', status: 401 });
    expect(unauthorized).toHaveBeenCalledOnce();
    window.removeEventListener('auth:unauthorized', unauthorized);

    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
    expect(await accept()).toMatchObject({ status: 0, detail: 'Failed to fetch' });
  });
});

import type { components } from '../generated/monitor-api';
import { api, apiPost, dataOf } from './client';
import type { ResolvedRoute } from './takerControllerContract';

type Schemas = components['schemas'];

export function cexPreTradeCheck(body: Schemas['CexPreTradeCheckRequest']) {
  return dataOf(api.POST('/api/taker-controller/cex/pre-trade-check', { body }));
}

export function quoteBisqExecution(body: Schemas['BisqExecutionQuoteRequest']) {
  return dataOf(api.POST('/api/taker-controller/bisq/execution/quote', { body }));
}

export function cexTradeflow(body: Schemas['CexTradeflowRequest']) {
  return dataOf(api.POST('/api/taker-controller/cex/tradeflow', { body }));
}

export type BisqAcceptance = Schemas['BisqExecutionAcceptRequest'];
export function acceptBisqExecution(body: BisqAcceptance) {
  return dataOf(api.POST('/api/taker-controller/bisq/execution/accept', { body }));
}

export interface ExecutionQuote {
  quote_id: string;
  expires_at: string;
  venue_coordinator_id?: string;
  offer_id: string;
  payment_method: string;
  fiat_amount: number;
  btc_amount: number;
  max_bond_sat: number;
  max_escrow_sat: number;
  bond_fee_sat: number;
  escrow_fee_sat: number;
  resolved_route?: ResolvedRoute;
  executable: boolean;
  blocked_reason?: string;
}

export function createExecutionQuote(payload: {
  offer_db_id: number;
  offer_id?: string;
  exchange: string;
  venue_coordinator_id?: string;
  amount: string;
  unit: 'btc' | 'fiat';
  payment_method?: string;
}) {
  return apiPost<ExecutionQuote>('/api/execution-quotes', payload);
}

export function fetchMMTransaction(id: number) {
  return dataOf(api.GET('/api/taker-controller/transactions/{id}', { params: { path: { id } } }));
}

export function cexWithdrawalTrack(provider: string, withdrawalId: string, clientRequestId?: string) {
  const query = { provider, withdrawal_id: withdrawalId, client_request_id: clientRequestId || undefined };
  return dataOf(api.GET('/api/taker-controller/cex/withdrawal-track', { params: { query } }));
}

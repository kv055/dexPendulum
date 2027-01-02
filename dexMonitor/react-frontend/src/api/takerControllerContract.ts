import type { components } from '../generated/monitor-api';

type Schemas = components['schemas'];

export type PreTradeCheckResult = Schemas['PreTradeCheckResult'];
export type PreTradeCheckReport = Schemas['PreTradeCheckReport'];
export type CexTradeflowResult = Schemas['CexTradeflowResult'];
export type ResolvedRoute = Schemas['ResolvedRoute'];
export type CexSpotBuyResult = Schemas['CexSpotBuyResult'];
export type CexHedgeOpenResult = Schemas['CexHedgeOpenResult'];
export type MMTransactionStatus = Schemas['MMTransactionStatus'];
export type WithdrawalTrackResult = Schemas['WithdrawalTrackResult'];
export type CexDepositAddress = Schemas['CexDepositAddress'];
export type DexConnectionMethod = Schemas['DexConnectionMethod'];
export type DexVenueConnection = Schemas['DexVenueConnection'];
export type TradeMode = Schemas['TradeMode'];

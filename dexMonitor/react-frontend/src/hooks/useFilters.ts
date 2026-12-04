import { createContext, useContext } from 'react';
import type { Filters, Offer, PaymentMethodGroup, TradeMode } from '../types';
import type { PriceLevel } from '../utils/priceLevels';

/**
 * Chart-overlay visibility is tracked per view: the Monitor chart shows all
 * offers unless unticked, while the Insights chart starts with everything
 * hidden and only draws explicitly ticked offers.
 */
export type ChartScope = 'monitor' | 'insights';

export interface LinkedPaymentMethodOption {
  name: string;
  aliases: string[];
  category: string;
}

export interface FiltersContextValue {
  filters: Filters;
  setFilters: (partial: Partial<Filters>) => void;
  resetFilters: () => void;
  offers: Offer[];
  filteredOffers: Offer[];
  /** Live/past table filters without profitMin/Max — used to size the net-profit slider. */
  offersForProfitRange: Offer[];
  /** Live/past table filters without premiumMin/Max — used to size the premium % slider. */
  offersForPremiumRange: Offer[];
  depthOffers: Offer[];
  paymentMethods: string[];
  /** Null while the payment-method catalog is loading or unavailable. */
  linkedPaymentMethods: Set<string> | null;
  /** Linked catalog methods available for fine-grained filtering. */
  linkedPaymentMethodOptions: LinkedPaymentMethodOption[] | null;
  /** Offer counts per payment method in the current monitor view (payment filter excluded). */
  paymentMethodCounts: Record<string, number>;
  groups: PaymentMethodGroup[];
  selectedOfferKey: string | null;
  setSelectedOfferKey: (key: string | null) => void;
  hoveredOhlcTime: number | null;
  setHoveredOhlcTime: (t: number | null) => void;
  /**
   * Price level clicked on the depth chart; the offers list (live and past)
   * narrows to offers priced inside it. Null shows every offer.
   */
  selectedPriceLevel: PriceLevel | null;
  setSelectedPriceLevel: (level: PriceLevel | null) => void;
  loading: boolean;
  refPrice: number | null;
  /** Score-0 offers in the current monitor filter view (premium, direction, etc.). */
  zeroTrustHiddenCount: number;
  /**
   * Trade mode the Live list prices offers with. Net premium/profit filters,
   * range bounds and sorting follow it. Always hedgeless while no hedge venue
   * is enabled, since hedgefull has no route then.
   */
  tradeMode: TradeMode;
  setTradeMode: (mode: TradeMode) => void;
  /** Whether the offer (by stable key, see buildStableOfferKey) is drawn on the scope's OHLC chart. */
  isChartOfferVisible: (scope: ChartScope, key: string) => boolean;
  toggleChartOfferKey: (scope: ChartScope, key: string) => void;
  /** Shows/hides all of `keys` on the chart (used by the table's header "select all" checkbox). */
  setChartOfferKeysVisible: (scope: ChartScope, keys: string[], visible: boolean) => void;
  /**
   * Hides every offer from the Insights chart, including ones that arrive
   * later — offers there render only when explicitly ticked. Used by the
   * Insights Live/Past switch to avoid drawing dozens of overlays at once.
   */
  hideAllChartOffers: () => void;
}

export const FiltersContext = createContext<FiltersContextValue | null>(null);

export function useFilters(): FiltersContextValue {
  const ctx = useContext(FiltersContext);
  if (!ctx) throw new Error('useFilters must be used inside <FiltersProvider>');
  return ctx;
}

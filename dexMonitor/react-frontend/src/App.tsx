import { Fragment, lazy, Suspense, useCallback, useEffect, useMemo, useState, type Dispatch, type ReactNode, type SetStateAction } from 'react';
import { HashRouter, Navigate, Route, Routes } from 'react-router';
import { useDashboard, type DashboardRequest } from './hooks/useDashboard';
import { useLiveOffers } from './hooks/useLiveOffers';
import { usePaymentMethodGroups } from './hooks/usePaymentMethodGroups';
import { FiltersProvider } from './context/FiltersContext';
import { TimezoneProvider } from './context/TimezoneContext';
import { PreferencesProvider } from './context/PreferencesContext';
import { AuthProvider } from './context/AuthContext';
import { CEXPermissionsProvider } from './context/CEXPermissionsContext';
import { useFilters } from './hooks/useFilters';
import { usePreferences } from './hooks/usePreferences';
import { useAuth } from './hooks/useAuth';
import { useMarketRequestParams } from './hooks/useMarketRequestParams';
import type { AnalyticsPastRange, MarketRequestParams } from './shared/marketParams';
import { LoginPage } from './components/LoginPage';
import { LoadingSpinner } from './components/LoadingSpinner';
import { ErrorBoundary, LazyView } from './components/ErrorBoundary';
import { Header } from './components/Header';
import { ResizableColumns } from './components/ResizableColumns';
import { TakerOpportunities } from './components/TakerOpportunities';
import { visibleTabs, type Tab } from './tabs';

const OHLCChart = lazy(() => import('./components/OHLCChart').then(module => ({ default: module.OHLCChart })));
const SettingsOverlay = lazy(() => import('./components/SettingsOverlay').then(module => ({ default: module.SettingsOverlay })));
const MmTransactionsLog = lazy(() => import('./components/MmTransactionsLog').then(module => ({ default: module.MmTransactionsLog })));
const LiquidityWorkspace = lazy(() => import('./components/LiquidityWorkspace').then(module => ({ default: module.LiquidityWorkspace })));
const TradingAccountsPanel = lazy(() => import('./components/TradingAccountsPanel').then(module => ({ default: module.TradingAccountsPanel })));
const PaymentMethodsPanel = lazy(() => import('./components/PaymentMethodsPanel').then(module => ({ default: module.PaymentMethodsPanel })));
const StatisticsView = lazy(() => import('./components/StatisticsView').then(module => ({ default: module.StatisticsView })));
const ResourcesView = lazy(() => import('./features/resources/ResourcesView').then(module => ({ default: module.ResourcesView })));
const AppSettingsPage = lazy(() => import('./components/AppSettingsPage').then(module => ({ default: module.AppSettingsPage })));

function TakerControllerView() {
  return (
    <div className="lg:flex-1 lg:min-h-0 flex flex-col gap-2 sm:gap-3">
      <ResizableColumns
        className="lg:flex-1"
        storageKey="dex-taker-controller-split"
        minRightPx={600}
        label="Resize transactions and liquidity panels"
        left={(
          <section className="bg-surface border border-border rounded-lg p-3 flex flex-col min-h-104 xl:min-h-0 overflow-hidden">
            <h3 className="text-[0.65rem] uppercase tracking-widest font-semibold text-muted mb-2 shrink-0">Transactions</h3>
            <div className="relative flex-1 min-h-0">
              <LazyView view="transactions" label="Loading transactions"><MmTransactionsLog /></LazyView>
            </div>
          </section>
        )}
        right={(
          <div className="bg-surface border border-border rounded-lg p-3 flex flex-col min-h-104 xl:min-h-0 overflow-hidden">
            <div className="relative flex-1 min-h-0">
              <LazyView view="liquidity workspace" label="Loading liquidity workspace"><LiquidityWorkspace /></LazyView>
            </div>
          </div>
        )}
      />
    </div>
  );
}

function InsightsView({ dashboard, onRequest, refreshLiveOffers }: {
  dashboard: ReturnType<typeof useDashboard>;
  onRequest: Dispatch<SetStateAction<DashboardRequest>>;
  refreshLiveOffers: (params: MarketRequestParams) => void;
}) {
  const { filters } = useFilters();
  const { params } = useMarketRequestParams();
  const { preferredTimezone } = usePreferences();
  const [pastRange, setPastRange] = useState<AnalyticsPastRange | null>(null);
  const { analyticsOrdersLoading, analyticsCappedLoading, error, extendOhlc } = dashboard;

  const handleCustomRangeChange = useCallback((range: { startDate: string; endDate: string } | null) => {
    setPastRange(range ? { ...range, timezone: preferredTimezone } : null);
  }, [preferredTimezone]);

  // useDashboard loads and polls for this request while the tab stays open.
  useEffect(() => {
    onRequest({ params, pastRange, active: true });
    return () => onRequest(current => ({ ...current, active: false }));
  }, [params, pastRange, onRequest]);

  useEffect(() => refreshLiveOffers(params), [params, refreshLiveOffers]);

  return (
    <div className="lg:flex-1 lg:min-h-0 flex flex-col gap-2 sm:gap-3">
      {error && (
        <div className="bg-error border border-red rounded-lg px-3 py-2 text-red text-sm shrink-0">
          {error}
        </div>
      )}

      <div className="lg:flex-1 bg-surface border border-border rounded-lg p-3 flex flex-col min-h-40 lg:min-h-0">
        <TakerOpportunities
          stats={dashboard.pastOrderStats}
          statsNetCapped={dashboard.pastOrderStatsNetCapped}
          statsNetMin={dashboard.pastOrderStatsNetMin}
          fastOrders={dashboard.fastPastProfitableOrders}
          detailedOrders={dashboard.detailedPastProfitableOrders}
          ordersLoading={analyticsOrdersLoading}
          cappedLoading={analyticsCappedLoading}
          maxFiatLimit={params.maxFiatLimit}
          onRefreshLive={() => void dashboard.refreshCore()}
          lastUpdatedAt={dashboard.lastUpdatedAt}
          customRangeLoading={pastRange != null && (analyticsOrdersLoading || analyticsCappedLoading)}
          onCustomRangeChange={handleCustomRangeChange}
          chart={(extraOffers, includeLiveOffers) => (
            <LazyView view="market chart" label="Loading market chart">
            <OHLCChart
              data={dashboard.ohlcData}
              loadedHours={Number(filters.hours)}
              allowExtend={dashboard.initialLoadComplete}
              onNeedMoreData={(hours, intervalMin) => void extendOhlc(hours, filters.cex, intervalMin, filters.fiat)}
              extraOffers={extraOffers}
              includeContextOffers={includeLiveOffers}
              fitToOffers
              chartScope="insights"
            />
            </LazyView>
          )}
        />
      </div>
    </div>
  );
}

function TradingView() {
  return (
    <div className="lg:flex-1 lg:min-h-0 lg:overflow-hidden flex flex-col gap-3">
      <div className="flex-1 min-h-0 overflow-hidden">
        <LazyView view="trading accounts" label="Loading trading accounts"><TradingAccountsPanel /></LazyView>
      </div>
      <div className="shrink-0 pt-1">
        <div className="mb-2 px-1 text-[0.6rem] font-semibold uppercase tracking-[0.18em] text-muted">
          Payment Method Catalog
        </div>
        <LazyView view="payment methods" label="Loading payment methods"><PaymentMethodsPanel /></LazyView>
      </div>
    </div>
  );
}

function AppShell() {
  const [request, setRequest] = useState<DashboardRequest>({ params: null, pastRange: null, active: false });
  const dashboard = useDashboard(request);
  const { pastOffers, loading, lastUpdatedAt } = dashboard;
  const { liveOffers, wssConnected, pollError, refreshForMarket } = useLiveOffers();
  const groups = usePaymentMethodGroups();
  const { preferredTimezone, hideZeroTrustScore } = usePreferences();
  const [settingsOpen, setSettingsOpen] = useState(false);

  const allOffers = useMemo(() => {
    const seen = new Set<number>();
    return [...liveOffers, ...pastOffers].filter(o => {
      if (seen.has(o.id)) return false;
      seen.add(o.id);
      return true;
    });
  }, [liveOffers, pastOffers]);

  const views: Record<Tab, ReactNode> = {
    insights: <InsightsView dashboard={dashboard} onRequest={setRequest} refreshLiveOffers={refreshForMarket} />,
    statistics: <LazyView view="statistics" label="Loading statistics"><StatisticsView lastUpdatedAt={lastUpdatedAt} /></LazyView>,
    resources: <LazyView view="resources" label="Loading resources"><ResourcesView /></LazyView>,
    trading: <TradingView />,
    takercontroller: <TakerControllerView />,
    settings: <LazyView view="settings" label="Loading settings"><AppSettingsPage /></LazyView>,
  };

  return (
    <TimezoneProvider timezone={preferredTimezone}>
      <FiltersProvider offers={allOffers} loading={loading} groups={groups} hideZeroTrustScore={hideZeroTrustScore}>
      <div className="min-h-dvh lg:h-dvh flex flex-col overflow-y-auto lg:overflow-hidden bg-bg text-text gap-1 sm:gap-2">
        <Header
          onOpenSettings={() => setSettingsOpen(true)}
          wssConnected={wssConnected}
          pollError={pollError}
        />

        {settingsOpen && (
          <ErrorBoundary viewName="settings">
            <Suspense fallback={null}>
              <SettingsOverlay onClose={() => setSettingsOpen(false)} />
            </Suspense>
          </ErrorBoundary>
        )}

        <Routes>
          {/* The key keeps the error screen of one view from staying on the next. */}
          {visibleTabs().map(({ id, path }) => <Route key={id} path={path} element={<Fragment key={id}>{views[id]}</Fragment>} />)}
          <Route path="*" element={<Navigate to="/" replace />} />
        </Routes>
      </div>
      </FiltersProvider>
    </TimezoneProvider>
  );
}

// AuthGate decides what to render based on session state: a brand spinner while
// the initial /api/auth/me is in flight, the login page when anonymous, and the
// full dashboard once authenticated.
function AuthGate() {
  const { status } = useAuth();
  if (status === 'loading') {
    return (
      <div className="relative min-h-dvh bg-bg">
        <LoadingSpinner label="Loading…" />
      </div>
    );
  }
  if (status === 'anon') {
    return <LoginPage />;
  }
  return (
    <CEXPermissionsProvider>
      <AppShell />
    </CEXPermissionsProvider>
  );
}

export default function App() {
  return (
    <ErrorBoundary viewName="dashboard">
      <PreferencesProvider>
        <AuthProvider>
          <HashRouter>
            <AuthGate />
          </HashRouter>
        </AuthProvider>
      </PreferencesProvider>
    </ErrorBoundary>
  );
}

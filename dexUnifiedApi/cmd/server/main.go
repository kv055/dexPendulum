package main

import (
	"bytes"
	"commons/apierror"
	"commons/exchangecredentials"
	"commons/fiat"
	"commons/logging"
	"commons/metrics"
	"commons/mmcapabilities"
	"commons/prices"
	"commons/session"
	"commons/tracing"
	"commons/tradecost"
	"commons/tradecost/cextrading"
	"context"
	"crypto/subtle"
	"database/sql"
	"dexunifiedapi/db"
	"dexunifiedapi/internal/accounthealth"
	"dexunifiedapi/internal/config"
	"dexunifiedapi/internal/dbmetrics"
	"dexunifiedapi/internal/lifecycle"
	"dexunifiedapi/internal/paymentnotifications"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// serviceName is the OpenTelemetry/logging identity for this binary.
const serviceName = "unified-api"

// sessionProtected reports whether a path is a browser-facing endpoint that
// requires a valid dashboard login session. Only the routes nginx exposes to the
// browser are gated; internal service-to-service endpoints
// (/api/accounts/health_check, /internal/*, /health, /metrics) carry no user
// cookie and must stay open. The payment_notifications READ endpoint is
// login-gated: it returns payment amounts/tx IDs and has no service consumer
// (the /internal/payment_notifications webhook ingest is separate, secret-gated).
func sessionProtected(path string) bool {
	return strings.HasPrefix(path, "/api/live_offers") ||
		strings.HasPrefix(path, "/api/cex_permissions") ||
		strings.HasPrefix(path, "/api/trade_cost_config") ||
		strings.HasPrefix(path, "/api/execution-quotes") ||
		strings.HasPrefix(path, "/api/payment_notifications") ||
		strings.HasPrefix(path, "/ws/live_offers")
}

var (
	// publicListenAddr enables the read-only public listener (see
	// public_listener.go). Empty means off.
	publicListenAddr string

	adminDatabaseURL          string
	databaseURL               string
	listenAddr                string
	paymentNotificationSecret string
	internalAPISecret         string
	// allowInsecureInternal permits the internal ingest endpoints to run without a
	// shared secret (local dev / tests). In prod it stays false, so an unset secret
	// fails CLOSED instead of leaving the endpoints open. Set via ALLOW_INSECURE_INTERNAL.
	allowInsecureInternal bool
	bisqGRPCHost          string
	bisqAPIPassword       string
	bisq2RESTHost         string
	bisq2APIPassword      string
	accountHealthInterval time.Duration
	capabilityMaxAge      time.Duration
	db                    *dbutil.DB
	capabilityStore       *mmcapabilities.Store
	exchangeCredStore     *exchangecredentials.Store
	priceManager          *prices.Manager
	lifecycleRepo         lifecycle.Repository
	paymentNotifications  *paymentnotifications.Service
)

var (
	cexPricesMu sync.RWMutex
	cexPrices   = map[string]float64{}
)

const (
	defaultCEX = "kraken"
)

var supportedCEXes = tradecost.SupportedCEXes()

var tradeCostEstimators map[string]*tradecost.TradeCostEstimator
var tradeRouteOptimizer *tradecost.TradeRouteOptimizer

func coreTablesReady() bool {
	var ready bool
	if err := db.QueryRow(`
		SELECT
			to_regclass('public.offers') IS NOT NULL
			AND to_regclass('public.snapshot_log') IS NOT NULL
	`).Scan(&ready); err != nil {
		return false
	}
	return ready
}

func getCexPrice(cex string) float64 {
	if priceManager != nil {
		return priceManager.Get(cex)
	}
	cexPricesMu.RLock()
	defer cexPricesMu.RUnlock()
	return cexPrices[cex]
}

func setCexPrice(cex string, p float64) {
	if priceManager != nil {
		priceManager.Set(cex, p)
		return
	}
	cexPricesMu.Lock()
	cexPrices[cex] = p
	cexPricesMu.Unlock()
	hub.broadcastForCex(cex)
}

// --- Init & Main ---

func configureServer() {
	publicListenAddr = strings.TrimSpace(os.Getenv("PUBLIC_LISTEN_ADDR"))
	// Under tests we run without a configured secret; allow insecure so the internal
	// handler tests exercise the empty-secret path. In prod this is opt-in only.
	allowInsecureInternal = runningUnderGoTest() ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("ALLOW_INSECURE_INTERNAL")), "true")
	if err := config.LoadRequiredDotEnv(".env"); err != nil {
		if runningUnderGoTest() {
			listenAddr = ":5010"
			paymentNotificationSecret = strings.TrimSpace(os.Getenv("PAYMENT_NOTIFICATIONS_SHARED_SECRET"))
			internalAPISecret = strings.TrimSpace(os.Getenv("INTERNAL_API_SECRET"))
			bisqGRPCHost = "localhost:9998"
			accountHealthInterval = time.Minute
			return
		}
		panic(err)
	}
	config.RequireEnvSet(
		"POSTGRES_UNIFIED_API_PASSWORD",
		"POSTGRES_MONITOR_PASSWORD",
		"POSTGRES_TAKER_CONTROLLER_PASSWORD",
		"POSTGRES_FIAT_CONTROLLER_PASSWORD",
	)
	adminDatabaseURL = config.PostgresAdminURLFromEnv()
	databaseURL = config.PostgresURLFromEnv()

	listenAddr = os.Getenv("LISTEN_ADDR")
	if listenAddr == "" {
		listenAddr = ":5010"
	}
	paymentNotificationSecret = strings.TrimSpace(os.Getenv("PAYMENT_NOTIFICATIONS_SHARED_SECRET"))
	internalAPISecret = strings.TrimSpace(os.Getenv("INTERNAL_API_SECRET"))
	bisqGRPCHost = strings.TrimSpace(os.Getenv("BISQ_GRPC_HOST"))
	if bisqGRPCHost == "" {
		bisqGRPCHost = "localhost:9998"
	}
	bisqAPIPassword = os.Getenv("BISQ_API_PASSWORD")
	bisq2RESTHost = strings.TrimSpace(os.Getenv("BISQ2_REST_HOST"))
	bisq2APIPassword = os.Getenv("BISQ2_API_PASSWORD")
	accountHealthInterval = accounthealth.ParseInterval(os.Getenv("ACCOUNT_HEALTH_INTERVAL"))
	capabilityMaxAge = mmcapabilities.ParseMaxAge(os.Getenv("MM_CEX_CAPABILITY_MAX_AGE"))

}

func runningUnderGoTest() bool {
	return strings.HasSuffix(os.Args[0], ".test") || strings.HasSuffix(os.Args[0], ".test.exe")
}

// prepareDatabase reconciles application roles before authenticating as the
// schema owner. Read-only column grants must wait for the candidate schema.
// Startup retains this step so rollback can restore the previous passwords.
// Schema migrations and seeds run only through the migrate subcommand.
func prepareDatabase() (adminDB, appDB *dbutil.DB, err error) {
	adminDB, err = dbutil.Open(adminDatabaseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open admin database: %w", err)
	}
	if err := adminDB.Ping(); err != nil {
		adminDB.Close()
		return nil, nil, fmt.Errorf("failed to ping admin database: %w", err)
	}
	if err := dbutil.EnsureAppRoles(adminDB, dbutil.RoleBootstrapConfig{
		DatabaseName:            config.EnvOrDefault("POSTGRES_DB", "dexarb"),
		UnifiedAPIPassword:      config.RequireEnv("POSTGRES_UNIFIED_API_PASSWORD"),
		MonitorPassword:         config.RequireEnv("POSTGRES_MONITOR_PASSWORD"),
		TakerControllerPassword: config.RequireEnv("POSTGRES_TAKER_CONTROLLER_PASSWORD"),
		FiatControllerPassword:  config.RequireEnv("POSTGRES_FIAT_CONTROLLER_PASSWORD"),
	}); err != nil {
		adminDB.Close()
		return nil, nil, fmt.Errorf("database admin setup error: %w", err)
	}
	appDB, err = dbutil.Open(databaseURL)
	if err != nil {
		adminDB.Close()
		return nil, nil, fmt.Errorf("failed to open database: %w", err)
	}
	if err := appDB.Ping(); err != nil {
		adminDB.Close()
		appDB.Close()
		return nil, nil, fmt.Errorf("failed to ping database: %w", err)
	}
	return adminDB, appDB, nil
}

func reconcileReadOnlyRoles(adminDB *dbutil.DB) error {
	return dbutil.ReconcileReadOnlyRoles(adminDB, dbutil.RoleBootstrapConfig{
		DatabaseName:          config.EnvOrDefault("POSTGRES_DB", "dexarb"),
		GrafanaROPassword:     config.EnvOrDefault("POSTGRES_GRAFANA_RO_PASSWORD", ""),
		MonitorPublicPassword: config.EnvOrDefault("POSTGRES_MONITOR_PUBLIC_PASSWORD", ""),
	})
}

// runMigrate applies roles, schema and seeds before candidate app activation.
// DDL uses the existing schema owner to preserve ownership and default grants.
func runMigrate() error {
	adminDB, appDB, err := prepareDatabase()
	if err != nil {
		return err
	}
	defer adminDB.Close()
	defer appDB.Close()
	if err := dbutil.EnsureUnifiedSchema(appDB); err != nil {
		return fmt.Errorf("schema migration error: %w", err)
	}
	if err := dbutil.ReconcileTransactionPrivileges(adminDB); err != nil {
		return fmt.Errorf("reconcile transaction privileges error: %w", err)
	}
	if err := reconcileReadOnlyRoles(adminDB); err != nil {
		return fmt.Errorf("reconcile read-only roles: %w", err)
	}
	if err := dbutil.SeedPaymentMethods(appDB); err != nil {
		return fmt.Errorf("payment methods seed error: %w", err)
	}
	return nil
}

func runServer() {
	logging.Init(serviceName)
	tpShutdown, err := tracing.Init(context.Background(), serviceName)
	if err != nil {
		slog.Warn("tracing init failed; continuing without traces", "err", err)
	}
	defer func() { _ = tpShutdown(context.Background()) }()

	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := runMigrate(); err != nil {
			slog.Error("database migration failed", "err", err)
			os.Exit(1)
		}
		slog.Info("database migration complete")
		return
	}

	adminDB, appDB, err := prepareDatabase()
	if err != nil {
		slog.Error("database setup error", "err", err)
		os.Exit(1)
	}
	defer adminDB.Close()
	db = appDB
	defer db.Close()
	if err := dbutil.CheckUnifiedSchema(db); err != nil {
		slog.Error("database schema is not ready; run ./server migrate before startup", "err", err)
		os.Exit(1)
	}
	if err := reconcileReadOnlyRoles(adminDB); err != nil {
		slog.Error("reconcile read-only roles", "err", err)
		os.Exit(1)
	}

	// Shared by HTTP handlers, the snapshot-push ingest, account-health checks and the
	// dbmetrics poller. 4 was too small and caused contention; Postgres allows 100.
	db.SetMaxOpenConns(12)
	db.SetMaxIdleConns(4)

	// One orchestrator serves every CEX: it picks the cheapest non-excluded CEX
	// internally via the cextrading engine. The map is kept (the shared instance
	// under each CEX key) only for CEX-name validation and optimizer adoption.
	orchestrator := tradecost.NewTradeCostEstimatorWithPersistedFees(db.DB)
	tradeCostEstimators = make(map[string]*tradecost.TradeCostEstimator, len(supportedCEXes))
	for _, c := range supportedCEXes {
		tradeCostEstimators[c] = orchestrator
		slog.Info("trade-cost CEX enabled", "cex", c, "fee_source", "persisted_exchange_snapshot")
	}
	tradeRouteOptimizer = tradecost.NewTradeRouteOptimizer(tradeCostEstimators)

	credentialStore := exchangecredentials.NewStore(db.DB)
	exchangeCredStore = credentialStore

	// Dashboard login session: unified-api only VALIDATES the shared dex_session
	// cookie (stored in the same Postgres `sessions` table dexMonitor creates);
	// dexMonitor owns creating/destroying sessions. Default Secure=true (prod is
	// HTTPS); set SESSION_COOKIE_SECURE=false for local HTTP dev.
	sessionCookieSecure := !strings.EqualFold(os.Getenv("SESSION_COOKIE_SECURE"), "false")
	sessionMgr := session.NewManager(db.DB, session.Config{CookieSecure: sessionCookieSecure})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lifecycleRepo = lifecycle.NewRepository(db)
	paymentNotifications = paymentnotifications.NewService(250)
	priceManager = prices.NewManager(supportedCEXes)
	priceManager.SetUpdateCallback(func(cex string) {
		hub.broadcastForCex(cex)
	})

	// Metrics registry — created early so price feeds, the live hub, account
	// health checks and the DB-backed business collector all report from start.
	metricsReg := metrics.NewServiceRegistry("unified-api")
	appMetrics = newServerMetrics(metricsReg.Registry)
	metricsReg.Registry.MustRegister(dbmetrics.NewCollector(db))
	priceManager.SetMetrics(prices.NewMetrics(metricsReg.Registry))

	if err := refreshPersistedCEXFees(ctx, db.DB, credentialStore); err != nil {
		slog.Error("initial CEX fee refresh incomplete; last-known complete snapshots remain usable", "err", err)
	}
	if err := refreshSnapshotRoutingContext(ctx); err != nil {
		slog.Error("initial snapshot routing context refresh failed; routing fail-closed", "err", err)
	}
	go listenSnapshotRoutingChanges(ctx, databaseURL)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := refreshSnapshotRoutingContext(ctx); err != nil {
					slog.Error("periodic snapshot routing context refresh failed; routing fail-closed", "err", err)
				}
			}
		}
	}()
	go runPeriodicCEXFeeRefresh(ctx, defaultCEXFeeRefreshInterval, func(refreshCtx context.Context) error {
		return refreshPersistedCEXFees(refreshCtx, db.DB, credentialStore)
	}, func(err error) {
		slog.Error("periodic CEX fee refresh incomplete; last-known complete snapshots remain usable", "err", err)
	})

	recorder := accounthealth.NewDBRecorder(db)

	go accounthealth.RunPeriodicAccountHealthCheck(
		ctx,
		accountHealthInterval,
		recorder,
		accounthealth.BisqAccountProvider,
		appMetrics.instrumentCheck(accounthealth.BisqAccountProvider, func(ctx context.Context) error {
			return accounthealth.CheckBisqAccountHealth(ctx, accounthealth.NewBisqGRPCAccountChecker(bisqGRPCHost, bisqAPIPassword, 0))
		}),
	)

	go accounthealth.RunPeriodicAccountHealthCheck(
		ctx,
		accountHealthInterval,
		recorder,
		"Bisq2",
		appMetrics.instrumentCheck("Bisq2", func(ctx context.Context) error {
			if bisq2RESTHost == "" {
				return fmt.Errorf("bisq2 not configured (BISQ2_REST_HOST is unset)")
			}
			checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(checkCtx, http.MethodGet,
				"http://"+bisq2RESTHost+"/api/v1/settings/version", nil)
			if err != nil {
				return fmt.Errorf("bisq2 health: build request: %w", err)
			}
			if bisq2APIPassword != "" {
				req.Header.Set("Authorization", "Bearer "+bisq2APIPassword)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return fmt.Errorf("bisq2 health: %w", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("bisq2 health: %w", apierror.FromResponse(resp, "the Bisq2 API"))
			}
			return nil
		}),
	)

	// Seed the cache before any REST or WebSocket traffic is served. PostgreSQL
	// remains authoritative; refresh failures later retain this complete book.
	startupRefreshCtx, cancelStartupRefresh := context.WithTimeout(ctx, 30*time.Second)
	if err := refreshLiveHub(startupRefreshCtx, nil); err != nil {
		slog.Error("initial live book hydration failed", "err", err)
	}
	cancelStartupRefresh()

	priceManager.Start(ctx)

	mux := http.NewServeMux()
	registerRoutes(mux)

	mux.Handle("GET /metrics", metricsReg.Handler())

	// Order matters: tracing.WrapHandler is outermost so it starts the server
	// span and continues any inbound trace context; RouteNamer is innermost so
	// it can read the matched route pattern and name the span accordingly.
	// LoadAndSave loads the shared session into context; Gate then rejects
	// unauthenticated requests to the browser-facing live-offers/trade-cost routes
	// (internal + health/metrics routes stay open — see sessionProtected).
	handler := tracing.WrapHandler(
		corsMiddleware(metricsReg.Middleware(
			sessionMgr.LoadAndSave(
				sessionMgr.Gate(sessionProtected)(tracing.RouteNamer(limitRequestBody(mux))),
			),
		)),
		serviceName,
	)

	// No WriteTimeout: the websocket handler hijacks the connection and manages its
	// own deadlines; a server-wide WriteTimeout would sever long-lived WS streams.
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		slog.Info("starting dexUnifiedApi server", "addr", listenAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "err", err)
			os.Exit(1)
		}
	}()
	var publicSrv *http.Server
	if publicListenAddr != "" {
		publicSrv = startPublicListener(publicListenAddr, metricsReg.Middleware)
	}

	// Block until SIGINT/SIGTERM (e.g. docker stop), then drain in-flight
	// requests and let the deferred tracer shutdown flush buffered spans.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	slog.Info("shutting down")
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "err", err)
	}
	if publicSrv != nil {
		if err := publicSrv.Shutdown(shutdownCtx); err != nil {
			slog.Error("public listener shutdown failed", "err", err)
		}
	}
}

// --- Middleware ---

// limitRequestBody caps the body of state-changing requests at
// maxInternalBodyBytes so a client cannot stream an unbounded body into the
// JSON decoders (generated handlers included). Handlers that need a stricter
// limit apply their own MaxBytesReader on top.
func limitRequestBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxInternalBodyBytes)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- Handlers ---

func handleLiveOffersREST(w http.ResponseWriter, r *http.Request) {
	sub := liveSubscription{
		cex:     queryCex(r),
		fiat:    queryFiat(r),
		capFiat: queryMaxFiatLimit(r),
	}
	payload := hub.computePayload(getCexPrice(sub.cex), sub)
	if payload == nil {
		http.Error(w, "live offers unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(payload)
}

func handleLiveOffersCountsREST(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]map[string]int{
		"raw_premium": hub.rawPremiumLiveCountsByFiat(),
	})
}

// fetchOfferLifecycle returns lifecycle (snapshot_time, price) points grouped by offer_db_id.
func fetchOfferLifecycle(ctx context.Context, ids []int64) map[int64][]LifecyclePoint {
	result := make(map[int64][]LifecyclePoint, len(ids))
	if len(ids) == 0 {
		return result
	}
	if lifecycleRepo == (lifecycle.Repository{}) && db != nil {
		lifecycleRepo = lifecycle.NewRepository(db)
	}
	points, err := lifecycleRepo.LoadByOfferIDs(ctx, ids)
	if err != nil {
		return result
	}
	for id, pts := range points {
		for _, pt := range pts {
			result[id] = append(result[id], LifecyclePoint{
				Time:          pt.Time,
				Price:         pt.Price,
				NetPremiumPct: pt.NetPremiumPct,
			})
		}
	}
	return result
}

// writeLifecycleEntries persists a computed snapshot of each live offer's
// metrics into the local order_lifecycle table, and updates best_route_cex /
// routing_profile / routing_fee_* on the offers table.
func writeLifecycleEntries(ctx context.Context, offers []liveOutOffer) {
	if len(offers) == 0 || db == nil {
		return
	}
	if lifecycleRepo == (lifecycle.Repository{}) {
		lifecycleRepo = lifecycle.NewRepository(db)
	}
	records := make([]lifecycle.Record, 0, len(offers))
	for _, o := range offers {
		full, minimum := lifecycleBreakdowns(o)
		records = append(records, lifecycle.Record{
			ID:               o.ID,
			Price:            o.Price,
			RefPrice:         o.RefPrice,
			PriceDiffPct:     o.PriceDiffPct,
			NetPremiumPct:    o.NetPremiumPct,
			CostBreakdown:    full,
			MinCostBreakdown: minimum,
		})
	}
	if err := lifecycleRepo.PersistSnapshot(ctx, records); err != nil {
		fmt.Printf("[Lifecycle] persist error: %v\n", err)
	}
}

// lifecycleBreakdowns picks the cost breakdowns persisted for a live offer.
// The hedgefull route is preferred. When no hedge venue can price it, a bid
// falls back to its hedgeless double-collateral route, just as an ask's
// spot-only route already replaces its empty hedgefull one in buildOutOffers.
// Without the fallback, bids record no costs while no hedge venue is enabled,
// and the closed-offer analysis marks every one of them non_premium.
//
// A minimum-size breakdown without a route is dropped rather than persisted:
// its zero cost would store the raw premium as the minimum-size net premium.
func lifecycleBreakdowns(o liveOutOffer) (tradecost.CostBreakdown, *tradecost.CostBreakdown) {
	full := o.CostBreakdown
	if full.RouteCEX == "" && o.HedgelessOnlyBreakdown != nil && o.HedgelessOnlyBreakdown.RouteCEX != "" {
		full = *o.HedgelessOnlyBreakdown
	}
	minimum := o.CostBreakdownMin
	if minimum != nil && minimum.RouteCEX == "" {
		minimum = o.HedgelessOnlyMin
	}
	if minimum != nil && minimum.RouteCEX == "" {
		minimum = nil
	}
	return full, minimum
}

// maxInternalBodyBytes bounds the internal ingest request bodies so a caller
// can't stream an unbounded payload into memory before decoding.
const maxInternalBodyBytes = 4 << 20 // 4 MiB

// internalSecretAuthorized reports whether an internal-ingest request is allowed.
// A configured secret must match in constant time; an empty secret is accepted
// only when allowInsecureInternal is set (dev/tests), so prod fails CLOSED rather
// than leaving the endpoint open when the secret is missing.
func internalSecretAuthorized(provided, expected string) bool {
	if expected == "" {
		return allowInsecureInternal
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

// internalSecretGate wraps a handler with the X-Internal-Secret check used by
// the internal ingest endpoints. It lets a service-to-service caller (no
// session cookie) reach a handler that would otherwise be behind the browser
// session gate. An empty configured secret fails closed unless
// allowInsecureInternal is set (dev/tests), matching internalSecretAuthorized.
func internalSecretGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !internalSecretAuthorized(r.Header.Get("X-Internal-Secret"), internalAPISecret) {
			http.Error(w, "unauthorized internal secret", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

const liveRefreshTimeout = 5 * time.Minute

// liveRefreshInProgress prevents overlapping hub refresh + lifecycle
// enrichment. A second trigger while one is running is accepted and dropped
// so the snapshot worker never waits on the previous cycle.
var liveRefreshInProgress atomic.Bool

// handleInternalLiveOffers is the snapshot worker's refresh trigger. Membership
// is loaded from PostgreSQL (WHERE is_live = TRUE). The body is optional: empty,
// {}, {"ok":true}, or a legacy offer array are all accepted. Enrichment is
// detached from the request so the worker's 15s client timeout cannot cancel it.
func handleInternalLiveOffers(w http.ResponseWriter, r *http.Request) {
	if !internalSecretAuthorized(r.Header.Get("X-Internal-Secret"), internalAPISecret) {
		http.Error(w, "unauthorized internal secret", http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxInternalBodyBytes))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	offers, err := decodeLiveRefreshBody(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	appMetrics.observePush()
	if !liveRefreshInProgress.CompareAndSwap(false, true) {
		slog.InfoContext(r.Context(), "live book refresh already in progress; skipping duplicate trigger")
		w.WriteHeader(http.StatusAccepted)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), liveRefreshTimeout)
	go func() {
		defer cancel()
		defer liveRefreshInProgress.Store(false)
		runInternalLiveRefresh(ctx, offers)
	}()
	w.WriteHeader(http.StatusAccepted)
}

func runInternalLiveRefresh(ctx context.Context, offers []LiveOffer) {
	if err := refreshSnapshotRoutingContext(ctx); err != nil {
		slog.ErrorContext(ctx, "refresh routing context for snapshot; routing fail-closed", "err", err)
	}
	if err := refreshLiveHub(ctx, offers); err != nil {
		slog.WarnContext(ctx, "live book refresh failed; retaining cached book", "err", err)
		return
	}
	refreshedOffers := hub.getOffers()
	price := getCexPrice(defaultCEX)
	outOffers := hub.computeOutOffers(price, liveSubscription{cex: defaultCEX})
	writeLifecycleEntries(ctx, outOffers)
	go resolveAndApplyPeachRatings(context.Background(), refreshedOffers, outOffers)
	go resolveAndApplyHodlHodlReviews(context.Background(), refreshedOffers, outOffers)
	fmt.Printf("[LiveHub] refreshed with %d live offers from PostgreSQL\n", len(refreshedOffers))
}

func waitLiveRefreshIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for liveRefreshInProgress.Load() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func decodeLiveRefreshBody(body []byte) ([]LiveOffer, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || string(body) == "null" {
		return nil, nil
	}
	switch body[0] {
	case '[':
		var offers []LiveOffer
		if err := json.Unmarshal(body, &offers); err != nil {
			return nil, err
		}
		return offers, nil
	case '{':
		var probe map[string]any
		if err := json.Unmarshal(body, &probe); err != nil {
			return nil, err
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("invalid live refresh body")
	}
}

func handleTradeCostConfig(w http.ResponseWriter, r *http.Request) {
	type cexInfo struct {
		Name string `json:"name"`
	}
	cexes := make([]cexInfo, 0, len(supportedCEXes))
	for _, name := range supportedCEXes {
		cexes = append(cexes, cexInfo{Name: name})
	}

	tiers := []map[string]string{
		{"value": "", "label": "Auto (congestion-based)"},
		{"value": "economic", "label": "Economic (cheapest, ~1h)"},
		{"value": "standard", "label": "Standard (balanced, ~30min)"},
		{"value": "fast", "label": "Fast (priority, ~10min)"},
		{"value": "express", "label": "Express (next block, ~2min)"},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"cexes":                cexes,
		"dex_routing_profiles": tradecost.DexRoutingProfiles(),
		"fee_tiers":            tiers,
	})
}

type cexCapabilitiesResponse struct {
	Exchanges []cexCapabilityExchange `json:"exchanges"`
	MaxAgeSec int64                   `json:"max_age_seconds"`
}

type cexFeeSnapshotStatus struct {
	SpotTakerFeePercent         *float64              `json:"spot_taker_fee_percent"`
	WithdrawalFeeBTC            *float64              `json:"withdrawal_fee_btc"`
	FuturesOpenTakerFeePercent  *float64              `json:"futures_open_taker_fee_percent"`
	FuturesCloseTakerFeePercent *float64              `json:"futures_close_taker_fee_percent"`
	FuturesFundingFeePercent    *float64              `json:"futures_funding_fee_percent"`
	FuturesFundingIntervalSecs  *int64                `json:"futures_funding_interval_seconds"`
	SpotAvailable               bool                  `json:"spot_available"`
	AskAvailable                bool                  `json:"ask_available"`
	BidAvailable                bool                  `json:"bid_available"`
	HedgeAvailable              bool                  `json:"hedge_available"`
	Stale                       bool                  `json:"stale"`
	FetchedAt                   *time.Time            `json:"fetched_at,omitempty"`
	LastAttemptedAt             *time.Time            `json:"last_attempted_at,omitempty"`
	LastError                   string                `json:"last_error,omitempty"`
	Spot                        cexFeeComponentStatus `json:"spot"`
	Withdrawal                  cexFeeComponentStatus `json:"withdrawal"`
	Hedge                       cexFeeComponentStatus `json:"hedge"`
}

type cexFeeComponentStatus struct {
	Available       bool       `json:"available"`
	Stale           bool       `json:"stale"`
	FetchedAt       *time.Time `json:"fetched_at,omitempty"`
	LastAttemptedAt *time.Time `json:"last_attempted_at,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	Source          string     `json:"source,omitempty"`
	ObservedFeeBTC  *float64   `json:"observed_fee_btc,omitempty"`
	ObservedAt      *time.Time `json:"observed_at,omitempty"`
}

type cexCapabilityExchange struct {
	mmcapabilities.ProviderState
	FeeSnapshot cexFeeSnapshotStatus `json:"fee_snapshot"`
}

func buildCEXCapabilityExchange(ctx context.Context, state mmcapabilities.ProviderState) cexCapabilityExchange {
	result := cexCapabilityExchange{ProviderState: state}
	fees, err := cextrading.ReadPersistedFees(ctx, db.DB, state.Exchange)
	if err != nil {
		slog.ErrorContext(ctx, "CEX fee snapshot status unavailable", "exchange", state.Exchange, "err", err)
		result.FeeSnapshot.LastError = "fee snapshot status is unavailable"
		return result
	}
	now := time.Now().UTC()
	if fees.SpotTakerFeeRate.Valid {
		result.FeeSnapshot.SpotTakerFeePercent = &fees.SpotTakerFeeRate.Float64
	}
	if fees.BTCWithdrawalFeeBTC.Valid {
		value := fees.BTCWithdrawalFeeBTC.Float64
		if state.Exchange == "coinbase" && tradeCostEstimators["coinbase"] != nil {
			value, result.FeeSnapshot.Withdrawal.Source = tradeCostEstimators["coinbase"].CoinbaseWithdrawalReserve(value)
		}
		result.FeeSnapshot.WithdrawalFeeBTC = &value
	}
	if fees.FuturesOpenTakerRate.Valid {
		result.FeeSnapshot.FuturesOpenTakerFeePercent = &fees.FuturesOpenTakerRate.Float64
	}
	if fees.FuturesCloseTakerRate.Valid {
		result.FeeSnapshot.FuturesCloseTakerFeePercent = &fees.FuturesCloseTakerRate.Float64
	}
	if fees.FuturesFundingRate.Valid {
		result.FeeSnapshot.FuturesFundingFeePercent = &fees.FuturesFundingRate.Float64
	}
	if fees.FundingIntervalSeconds.Valid {
		result.FeeSnapshot.FuturesFundingIntervalSecs = &fees.FundingIntervalSeconds.Int64
	}
	result.FeeSnapshot.AskAvailable = fees.SpotTakerFeeRate.Valid && (fees.SpotFetchedAt.Valid || fees.FetchedAt.Valid)
	result.FeeSnapshot.BidAvailable = result.FeeSnapshot.AskAvailable && fees.BTCWithdrawalFeeBTC.Valid && (fees.WithdrawalFetchedAt.Valid || fees.FetchedAt.Valid)
	result.FeeSnapshot.SpotAvailable = result.FeeSnapshot.BidAvailable
	result.FeeSnapshot.HedgeAvailable = fees.FuturesOpenTakerRate.Valid && fees.FuturesCloseTakerRate.Valid && fees.FuturesFundingRate.Valid && fees.FundingIntervalSeconds.Valid && fees.FundingIntervalSeconds.Int64 > 0 && (fees.HedgeFetchedAt.Valid || fees.FetchedAt.Valid)
	result.FeeSnapshot.Spot = feeComponentStatus(result.FeeSnapshot.AskAvailable, fees.SpotStale(now), fees.SpotFetchedAt, fees.SpotLastAttemptedAt, fees.SpotLastError)
	withdrawalSource := strings.TrimSpace(fees.WithdrawalFeeSource.String)
	if result.FeeSnapshot.Withdrawal.Source == "" {
		result.FeeSnapshot.Withdrawal.Source = withdrawalSource
	}
	result.FeeSnapshot.Withdrawal = feeComponentStatus(fees.BTCWithdrawalFeeBTC.Valid && (fees.WithdrawalFetchedAt.Valid || fees.FetchedAt.Valid), fees.WithdrawalStale(now), fees.WithdrawalFetchedAt, fees.WithdrawalLastAttemptedAt, fees.WithdrawalLastError)
	if state.Exchange == "coinbase" && tradeCostEstimators["coinbase"] != nil && result.FeeSnapshot.WithdrawalFeeBTC != nil {
		_, result.FeeSnapshot.Withdrawal.Source = tradeCostEstimators["coinbase"].CoinbaseWithdrawalReserve(fees.BTCWithdrawalFeeBTC.Float64)
	} else {
		result.FeeSnapshot.Withdrawal.Source = withdrawalSource
	}
	if fees.WithdrawalFeeObservedBTC.Valid {
		value := fees.WithdrawalFeeObservedBTC.Float64
		result.FeeSnapshot.Withdrawal.ObservedFeeBTC = &value
	}
	if fees.WithdrawalFeeObservedAt.Valid {
		value := fees.WithdrawalFeeObservedAt.Time.UTC()
		result.FeeSnapshot.Withdrawal.ObservedAt = &value
	}
	result.FeeSnapshot.Hedge = feeComponentStatus(result.FeeSnapshot.HedgeAvailable, fees.HedgeStale(now), fees.HedgeFetchedAt, fees.HedgeLastAttemptedAt, fees.HedgeLastError)
	result.FeeSnapshot.Stale = result.FeeSnapshot.Spot.Stale || result.FeeSnapshot.Withdrawal.Stale || (state.Hedge.Supported && result.FeeSnapshot.Hedge.Stale)
	if fees.FetchedAt.Valid {
		value := fees.FetchedAt.Time.UTC()
		result.FeeSnapshot.FetchedAt = &value
	}
	if fees.LastAttemptedAt.Valid {
		value := fees.LastAttemptedAt.Time.UTC()
		result.FeeSnapshot.LastAttemptedAt = &value
	}
	result.FeeSnapshot.LastError = strings.TrimSpace(fees.LastError.String)
	return result
}

func feeComponentStatus(available, stale bool, fetched, attempted sql.NullTime, lastError sql.NullString) cexFeeComponentStatus {
	status := cexFeeComponentStatus{Available: available, Stale: stale, LastError: strings.TrimSpace(lastError.String)}
	if fetched.Valid {
		value := fetched.Time.UTC()
		status.FetchedAt = &value
	}
	if attempted.Valid {
		value := attempted.Time.UTC()
		status.LastAttemptedAt = &value
	}
	return status
}

func currentCapabilityStore() *mmcapabilities.Store {
	if capabilityStore == nil && db != nil {
		capabilityStore = mmcapabilities.NewStore(db, capabilityMaxAge)
	}
	return capabilityStore
}

func handleCEXPermissions(w http.ResponseWriter, r *http.Request) {
	store := currentCapabilityStore()
	if store == nil {
		writeError(w, fmt.Errorf("MM capability store is unavailable"))
		return
	}
	if r.Method == http.MethodPut {
		var input struct {
			SpotEnabled     *bool   `json:"spot_enabled"`
			HedgeEnabled    *bool   `json:"hedge_enabled"`
			HedgeInstrument *string `json:"hedge_instrument"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			http.Error(w, fmt.Sprintf("invalid policy: %v", err), http.StatusBadRequest)
			return
		}
		if input.SpotEnabled == nil || input.HedgeEnabled == nil {
			http.Error(w, "spot_enabled and hedge_enabled are required", http.StatusBadRequest)
			return
		}
		providerParam := r.PathValue("provider")
		prevInstrument := ""
		if currentState, stateErr := store.State(r.Context(), providerParam); stateErr == nil {
			prevInstrument = currentState.Policy.HedgeInstrument
		}
		policy := mmcapabilities.Policy{
			SpotEnabled:     *input.SpotEnabled,
			HedgeEnabled:    *input.HedgeEnabled,
			HedgeInstrument: prevInstrument,
		}
		instrumentChanged := false
		if input.HedgeInstrument != nil {
			nextInstrument := strings.TrimSpace(*input.HedgeInstrument)
			instrumentChanged = !strings.EqualFold(nextInstrument, prevInstrument)
			policy.HedgeInstrument = nextInstrument
		}
		state, err := store.UpdatePolicy(r.Context(), providerParam, policy)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if instrumentChanged && db != nil && exchangeCredStore != nil {
			refreshCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			if feeErr := refreshProviderFees(refreshCtx, db.DB, exchangeCredStore, state.Exchange); feeErr != nil {
				slog.WarnContext(r.Context(), "refresh CEX fees after hedge instrument update", "exchange", state.Exchange, "instrument", state.ActiveHedgeInstrument, "err", feeErr)
			}
			cancel()
		}
		if err := refreshLiveCapabilityPolicy(r.Context()); err != nil {
			slog.ErrorContext(r.Context(), "refresh MM CEX policy after update; routing fail-closed", "err", err)
		}
		writeJSON(w, buildCEXCapabilityExchange(r.Context(), state))
		return
	}
	states, err := store.States(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	maxAge := capabilityMaxAge
	if maxAge <= 0 {
		maxAge = mmcapabilities.DefaultMaxAge
	}
	exchanges := make([]cexCapabilityExchange, 0, len(states))
	for _, state := range states {
		exchanges = append(exchanges, buildCEXCapabilityExchange(r.Context(), state))
	}
	writeJSON(w, cexCapabilitiesResponse{Exchanges: exchanges, MaxAgeSec: int64(maxAge / time.Second)})
}

func refreshLiveCapabilityPolicy(ctx context.Context) error {
	store := currentCapabilityStore()
	if store == nil {
		all := mmcapabilities.CostSupportedProviderIDs()
		hub.setCapabilityExclusions(all, all)
		return fmt.Errorf("MM capability store is unavailable")
	}
	states, err := store.States(ctx)
	if err != nil {
		all := mmcapabilities.CostSupportedProviderIDs()
		hub.setCapabilityExclusions(all, all)
		return err
	}
	policySpot, policyHedge := mmcapabilities.EffectiveExclusions(states)
	hub.setCapabilityExclusions(policySpot, policyHedge)
	return nil
}

// refreshTransactionalRoutingSettings loads the operator's route preference.
// A failed read deliberately clears the cached profile so offers are never
// forwarded with a route derived from stale liquidity settings.
func refreshTransactionalRoutingSettings(ctx context.Context) error {
	settings, err := loadTransactionalRoutingSettings(ctx)
	if err != nil {
		hub.setTransactionalRoutingSettings(transactionalRoutingSettings{})
		return err
	}
	hub.setTransactionalRoutingSettings(settings)
	return nil
}

func loadTransactionalRoutingSettings(ctx context.Context) (transactionalRoutingSettings, error) {
	if db == nil {
		return transactionalRoutingSettings{}, fmt.Errorf("database is unavailable")
	}
	var (
		settings transactionalRoutingSettings
		amount   sql.NullFloat64
	)
	err := db.QueryRowContext(ctx, `
		SELECT fiat_currency, amount_source, amount_fiat, trade_mode,
		       target_direction, fee_tier, coupled_hedge, config_version
		FROM transactional_liquidity_settings
		WHERE id = 1
	`).Scan(&settings.FiatCurrency, &settings.AmountSource, &amount, &settings.TradeMode,
		&settings.TargetDirection, &settings.FeeTier, &settings.CoupledHedge, &settings.ConfigVersion)
	if err != nil {
		return transactionalRoutingSettings{}, fmt.Errorf("load transactional liquidity settings: %w", err)
	}
	if amount.Valid {
		value := amount.Float64
		settings.AmountFiat = &value
	}
	if settings.FeeTier == "" {
		settings.FeeTier = "economic"
	}
	return settings, nil
}

func refreshSnapshotRoutingContext(ctx context.Context) error {
	settings, settingsErr := loadTransactionalRoutingSettings(ctx)
	store := currentCapabilityStore()
	var states []mmcapabilities.ProviderState
	var capabilityErr error
	if store == nil {
		capabilityErr = fmt.Errorf("MM capability store is unavailable")
	} else {
		states, capabilityErr = store.States(ctx)
	}
	spot, hedge := mmcapabilities.EffectiveExclusions(states)
	if capabilityErr != nil {
		spot = mmcapabilities.CostSupportedProviderIDs()
		hedge = mmcapabilities.CostSupportedProviderIDs()
	}
	if settingsErr != nil {
		settings = transactionalRoutingSettings{}
	}
	spotBlockCode := capabilityLegBlockCode(states, true)
	hedgeBlockCode := capabilityLegBlockCode(states, false)
	if capabilityErr != nil {
		spotBlockCode = "routing_context_unavailable"
		hedgeBlockCode = "routing_context_unavailable"
	}
	hub.setSnapshotRoutingContext(settings, spot, hedge, spotBlockCode, hedgeBlockCode)
	if settingsErr != nil || capabilityErr != nil {
		return fmt.Errorf("load snapshot routing context: settings=%v capabilities=%v", settingsErr, capabilityErr)
	}
	return nil
}

func capabilityLegBlockCode(states []mmcapabilities.ProviderState, spot bool) string {
	eligible := false
	stale := false
	for _, state := range states {
		if !state.CostSupported {
			continue
		}
		leg := state.Hedge
		if spot {
			leg = state.Spot
		}
		if leg.EffectiveEnabled {
			eligible = true
		}
		for _, blocker := range leg.Blockers {
			if blocker.Code == mmcapabilities.BlockStale {
				stale = true
			}
		}
	}
	if !eligible && stale {
		return "stale_permission_checks"
	}
	return ""
}

type accountHealthResponse struct {
	Provider  string `json:"provider"`
	Status    string `json:"status"`
	Healthy   bool   `json:"healthy"`
	Message   string `json:"message"`
	CheckedAt string `json:"checked_at"`
}

func handleAccountHealthCheck(w http.ResponseWriter, r *http.Request) {
	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	if provider == "" {
		http.Error(w, "provider query parameter is required", http.StatusBadRequest)
		return
	}
	if !strings.EqualFold(provider, accounthealth.BisqAccountProvider) {
		http.Error(w, "unsupported provider "+provider+"; supported providers: Bisq", http.StatusBadRequest)
		return
	}

	recorder := accounthealth.NewDBRecorder(db)
	if err := recorder.EnsureAccount(r.Context(), accounthealth.BisqAccountProvider); err != nil {
		writeError(w, err)
		return
	}

	err := accounthealth.CheckBisqAccountHealth(
		r.Context(),
		accounthealth.NewBisqGRPCAccountChecker(bisqGRPCHost, bisqAPIPassword, 0),
	)
	healthy := err == nil
	if updateErr := recorder.UpdateAccountHealth(r.Context(), accounthealth.BisqAccountProvider, healthy); updateErr != nil {
		writeError(w, updateErr)
		return
	}

	status := "healthy"
	message := "Bisq payment accounts are reachable."
	if err != nil {
		status = "unhealthy"
		message = err.Error()
	}

	writeJSON(w, accountHealthResponse{
		Provider:  accounthealth.BisqAccountProvider,
		Status:    status,
		Healthy:   healthy,
		Message:   message,
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	if !coreTablesReady() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, map[string]string{
			"status":    "starting",
			"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05"),
		})
		return
	}

	writeJSON(w, map[string]string{
		"status":    "ok",
		"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05"),
	})
}

// --- Query helpers ---

func queryCex(r *http.Request) string {
	cex := r.URL.Query().Get("cex")
	if tradeCostEstimators[cex] != nil {
		return cex
	}
	return defaultCEX
}

func queryFiat(r *http.Request) string {
	currency, ok := fiat.Normalize(r.URL.Query().Get("fiat"))
	if !ok {
		return "EUR"
	}
	return currency
}

func writeJSON(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

// apiErrorOptions keep unexpected causes out of responses: raw errors can leak
// DB/driver internals. The cause is logged under the reference in the response.
var apiErrorOptions = apierror.Options{Service: "the Unified API"}

func writeError(w http.ResponseWriter, err error) {
	writeAPIError(w, http.StatusInternalServerError, err)
}

// writeAPIError answers with the shared {"error","code","detail","ref"} shape.
func writeAPIError(w http.ResponseWriter, status int, err error) {
	status, body, ref := apierror.Describe(err, status, apiErrorOptions)
	if ref != "" || status >= http.StatusInternalServerError {
		slog.Error("request failed", "status", status, "ref", ref, "code", body.Code, "err", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

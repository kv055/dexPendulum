package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"dexTakerController/internal/accounthealth"
	"dexTakerController/internal/api"
	"dexTakerController/internal/bisqexec"
	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/dexconnections"
	"dexTakerController/internal/dexnotify"
	"dexTakerController/internal/dexrelay"
	"dexTakerController/internal/dexrelease"
	"dexTakerController/internal/exchangeconnectors/cex"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/bisq2"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	hhescrow "dexTakerController/internal/exchangeconnectors/dex/hodlhodl/escrow"
	"dexTakerController/internal/exchangeconnectors/dex/mostro"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"dexTakerController/internal/healthcheck"
	"dexTakerController/internal/hedgestream"
	"dexTakerController/internal/lndhealth"
	"dexTakerController/internal/lsp"
	"dexTakerController/internal/magma"
	takermetrics "dexTakerController/internal/metrics"
	"dexTakerController/internal/pretrade"
	"dexTakerController/internal/swap"
	"dexTakerController/internal/tradeflow"
	lnd "dexTakerController/internal/wallethub"

	"commons/credentialcrypto"
	"commons/logging"
	"commons/metrics"
	"commons/mmcapabilities"
	"commons/peach"
	"commons/telegram"
	"commons/tracing"
	boltzlib "github.com/BoltzExchange/boltz-client/v2/pkg/boltz"
	"github.com/cenkalti/backoff/v5"

	"gorm.io/gorm"
)

// paymentMethodSnapshot converts a payment_methods DB row into the pre-trade
// checker's view of it.
func paymentMethodSnapshot(row *db.PaymentMethod) *pretrade.PaymentMethodSnapshot {
	return &pretrade.PaymentMethodSnapshot{
		Name:      row.Name,
		Category:  row.Category,
		AccountID: row.AccountID,
		IsActive:  row.IsActive,
		IsLinked:  row.IsLinked,
		Priority:  row.Priority,
	}
}

func splitCSV(raw string) []string {
	var values []string
	for _, value := range strings.Split(raw, ",") {
		if value = strings.TrimSpace(value); value != "" {
			values = append(values, value)
		}
	}
	return values
}

func main() {
	// ── Config ────────────────────────────────────────────────────────────────
	databaseURL := resolveDatabaseURL()
	hhBaseURL := envOr("HODLHODL_URL", "")
	hhEscrowSeed := envOr("HODLHODL_ESCROW_SEED", "")
	hhEscrowPaymentPassword := envOr("HODLHODL_ESCROW_PAYMENT_PASSWORD", "")
	mostroMnemonic := envOr("MOSTRO_MNEMONIC", "")
	mostroIdentityLabel := envOr("MOSTRO_IDENTITY_LABEL", "default")
	mostroRelays := splitCSV(envOr("MOSTRO_RELAYS", "wss://relay.mostro.network,wss://nos.lol,wss://mostro-p2p.tech,wss://relay.damus.io,wss://relay.snort.social,wss://relay.primal.net"))
	dexReleaseToken := envOr("DEX_RELEASE_WEBHOOK_TOKEN", "")
	binanceBaseURL := envOr("BINANCE_API_BASE_URL", "")
	binanceFuturesBaseURL := envOr("BINANCE_FUTURES_API_BASE_URL", "")
	krakenBaseURL := envOr("KRAKEN_API_BASE_URL", "")
	krakenFuturesBaseURL := envOr("KRAKEN_FUTURES_API_BASE_URL", "")
	coinbaseBaseURL := envOr("COINBASE_API_BASE_URL", "")
	fiatControllerURL := envOr("FIAT_CONTROLLER_URL", "http://fiat-controller:8080")
	fiatControllerHeartbeatSecret := envOr("FIAT_CONTROLLER_HEARTBEAT_SECRET", envOr("PUSHPUSH_HEARTBEAT_SECRET", ""))
	bisqGRPCHost := envOr("BISQ_GRPC_HOST", "localhost:9998")
	bisqAPIPassword := envOr("BISQ_API_PASSWORD", "")
	robosatsURL := envOr("ROBOSATS_URL", "")
	boltzURL := strings.TrimRight(envOr("BOLTZ_URL", ""), "/")
	bisq2RESTHost := envOr("BISQ2_REST_HOST", "")
	bisq2APIPassword := envOr("BISQ2_API_PASSWORD", "")
	peachBaseURL := envOr("PEACH_API_URL", "")
	peachNetwork := envOr("PEACH_NETWORK", "mainnet")
	peachMnemonic := envOr("PEACH_MNEMONIC", "")
	peachReturnAddress := strings.TrimSpace(envOr("PEACH_RETURN_ADDRESS", ""))
	telegramCfg := telegram.LoadConfig("DEXTAKER")
	torProxyURL := envOr("TOR_PROXY_URL", "")
	// The same secret gates every inbound API/WS route (except health, metrics
	// and the self-authenticating webhooks). Running without it leaves wallet
	// and trading endpoints open to anything on the Docker network, so refuse
	// to start unless that is explicitly opted into for local dev.
	internalAPISecret := strings.TrimSpace(os.Getenv("INTERNAL_API_SECRET"))
	if err := validateInternalAuth(internalAPISecret); err != nil {
		log.Fatal(err)
	}
	apiAddr := envOr("API_ADDR", ":5001")
	lndHost := envOr("LND_HOST", "")
	lndTLSCertPath := envOr("LND_TLS_CERT_PATH", "")
	lndMacaroonPath := envOr("LND_MACAROON_PATH", "")
	lndSeedMnemonicFile := envOr("LND_SEED_MNEMONIC_FILE", "")
	lndAEZEEDPassphraseFile := envOr("LND_AEZEED_PASSPHRASE_FILE", "")
	lndRecoveryWindow := envOr("LND_RECOVERY_WINDOW", "")
	bitcoindRPCURL := envOr("LND_BITCOIND_RPC_URL", "")
	bitcoindRPCUser := envOr("LND_BITCOIND_RPCUSER", "")
	bitcoindRPCPass := envOr("LND_BITCOIND_RPCPASS", "")
	accountHealthInterval := parseAccountHealthInterval(envOr("ACCOUNT_HEALTH_INTERVAL", ""))
	healthcheckInterval := parseAccountHealthInterval(envOr("HEALTHCHECK_INTERVAL", "30s"))
	bisqFiatEscalationDelay := parseDurationOr(envOr("BISQ_FIAT_ESCALATION_AFTER", "2h"), 2*time.Hour)
	fiatArrivedAlertAfter := parseDurationOr(envOr("DEX_FIAT_ARRIVED_ALERT_AFTER", "30m"), 30*time.Minute)
	limits := tradeLimits()
	lndBackupInterval := parseLNDBackupInterval(envOr("LND_BACKUP_INTERVAL", ""), accountHealthInterval)

	// Graceful shutdown context for long-running stream.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// ── Observability ─────────────────────────────────────────────────────────
	// Structured JSON logs on stdout (Alloy → Loki). slog.SetDefault also routes
	// the stdlib log package through the same handler, so existing log.Printf
	// call sites come out as JSON too.
	logging.Init("takercontroller")
	if shutdownTracing, err := tracing.Init(ctx, "takercontroller"); err != nil {
		log.Printf("warning: tracing init: %v", err)
	} else {
		defer func() { _ = shutdownTracing(context.Background()) }()
	}
	metricsReg := metrics.NewServiceRegistry("takercontroller")
	takermetrics.Register(metricsReg.Registry)
	telegram.RegisterMetrics(metricsReg.Registry)
	startupState := api.NewStartupState()
	startupState.RegisterMetrics(metricsReg.Registry)
	// Start the listener before any network dependency. This keeps liveness,
	// readiness and startup diagnostics available during daemon restarts.
	var workerWG sync.WaitGroup
	startWorker := func(fn func()) {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			fn()
		}()
	}

	apiServer := api.NewServer(apiAddr, nil).
		WithInternalSecret(internalAPISecret).
		WithMetrics(metricsReg).
		WithStartupState(startupState)
	startWorker(func() {
		if err := apiServer.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("api server failed: %v", err)
			stop()
		}
	})

	// ── Database ──────────────────────────────────────────────────────────────
	database, err := connectDatabaseWithRetry(ctx, databaseURL, startupState)
	if err != nil {
		log.Printf("database bootstrap stopped: %v", err)
		stop()
		waitForWorkers(&workerWG, 30*time.Second)
		return
	}
	rawDatabase, err := database.DB()
	if err != nil {
		log.Printf("MM capability database handle: %v", err)
		stop()
		waitForWorkers(&workerWG, 30*time.Second)
		db.Close(database)
		return
	}
	capabilityStore := mmcapabilities.NewStore(rawDatabase, mmcapabilities.ParseMaxAge(os.Getenv("MM_CEX_CAPABILITY_MAX_AGE")))

	repo := db.NewTransactionRepository(database).WithTradeLimits(limits)
	transactionalLiquiditySettingsRepo := db.NewTransactionalLiquiditySettingsRepository(database)
	preTradeSettingsRepo := db.NewPreTradeSettingsRepository(database)
	lspChannelConfigRepo := db.NewLSPChannelConfigRepository(database)
	lspMagmaOrderRepo := db.NewLSPMagmaOrderRepository(database)
	submarineSwapRepo := db.NewSubmarineSwapRepository(database)
	takermetrics.RegisterTradeStats(metricsReg.Registry, repo)
	magmaCoordinator := &magma.Coordinator{
		Client:             magma.NewClient(strings.TrimRight(envOr("MAGMA_LSP_BASE_URL", ""), "/")),
		Offers:             magma.NewOffersClient(envOr("AMBOSS_GRAPHQL_URL", ""), envOr("AMBOSS_API_KEY", "")),
		Store:              db.NewMagmaOrderStore(lspMagmaOrderRepo),
		LSPRegistrar:       db.NewLSPConfigRegistrar(lspChannelConfigRepo),
		DefaultPool:        magma.Pool(envOr("MAGMA_LSP_DEFAULT_POOL", string(magma.PoolRecommended))),
		DefaultFeeLimitSat: envInt64Or("MAGMA_LSP_PAY_FEE_LIMIT_SAT", 1000),
	}

	lndAccount, err := repo.EnsureAccount(ctx, db.LNDAccountProvider)
	if err != nil {
		log.Fatalf("failed to ensure LND account row: %v", err)
	}

	fileInitCfg, err := loadLNDInitConfig(
		lndSeedMnemonicFile,
		lndAEZEEDPassphraseFile,
		lndRecoveryWindow,
	)
	if err != nil {
		log.Fatalf("invalid LND wallet secret configuration: %v", err)
	}
	if err := importLNDSeedFromFile(ctx, repo, int64(lndAccount.ID), fileInitCfg); err != nil {
		log.Fatalf("failed to import LND seed into database: %v", err)
	}

	// LND wallet bootstrap is defined below (lndInit) so it runs automatically at
	// startup — generating and storing the wallet password when none exists yet —
	// or on demand from the UI via POST /api/lnd/wallet/init.

	// ── Bitcoin ───────────────────────────────────────────────────────────────
	coreRPC := bitcoin.NewCoreRPCClient(bitcoindRPCURL, bitcoindRPCUser, bitcoindRPCPass)
	btc := bitcoin.NewNetworkDataFetcher()
	if strings.TrimSpace(bitcoindRPCURL) != "" {
		btc = btc.WithCoreRPC(coreRPC)
	}

	// ── HodlHodl ─────────────────────────────────────────────────────────────
	hh, err := hodlHodlClientFromDB(ctx, repo, hhBaseURL)
	if err != nil {
		log.Printf("warning: failed to load HodlHodl credentials from database: %v", err)
		hh = hodlhodl.NewClient(hhBaseURL, "")
	}
	hh.WithCredentialLoader(func(loadCtx context.Context) (string, string, error) {
		return hodlHodlCredentialsFromDB(loadCtx, repo)
	})

	// ── Bisq / RoboSats ──────────────────────────────────────────────────────
	bq := bisq.NewClient(bisqGRPCHost, bisqAPIPassword)
	dbRobosatsAuthToken, err := robosatsAuthTokenFromDB(ctx, repo)
	if err != nil {
		log.Printf("warning: failed to load Robosats token from database: %v", err)
	}
	rs := robosats.NewClient(robosats.Config{
		BaseURL:   robosatsURL,
		AuthToken: dbRobosatsAuthToken,
		ProxyURL:  torProxyURL,
	})
	b2 := bisq2.NewClient(bisq2RESTHost, bisq2APIPassword, nil)

	// ── Telegram (shared bot: trade-chat relay + anomaly alerts, DEXTAKER webhook) ─
	// Config is seeded from env (LoadConfig("DEXTAKER")) for backwards compatibility,
	// then overridden by the shared telegram_settings DB row when present. The
	// store is the hot-reloadable runtime holder; the poller below keeps it in
	// sync with the DB row so the UI can change credentials without a restart.
	telegramSettingsRepo := db.NewTelegramSettingsRepository(database)
	if err := telegramSettingsRepo.EncryptLegacyBotToken(ctx); err != nil {
		log.Printf("warning: encrypt legacy telegram bot_token: %v", err)
	}
	seedCfg := telegramCfg
	var pushpushWebhookURL atomic.Value // string; a set PUSHPUSH webhook owns the bot's updates
	pushpushWebhookURL.Store("")
	if row, err := telegramSettingsRepo.Get(ctx); err == nil && strings.TrimSpace(row.BotToken) != "" {
		pushpushWebhookURL.Store(strings.TrimSpace(row.PushpushWebhookURL))
		webhookURL := strings.TrimSpace(row.DextakerWebhookURL)
		if webhookURL == "" {
			webhookURL = telegramCfg.WebhookURL
		}
		seedCfg = telegram.Config{
			Token:      row.BotToken,
			ChatID:     row.ChatID,
			WebhookURL: webhookURL,
		}
	} else if err != nil && err != db.ErrTelegramSettingsNotFound {
		log.Printf("warning: load telegram settings: %v", err)
	}
	telegramStore := telegram.NewStore(seedCfg, &http.Client{Timeout: 10 * time.Second})
	tgClient := telegramStore.Client()
	chatRelay := telegram.NewChatRelay(tgClient, nil)
	dexPaymentResolver := dexaccount.NewPaymentResolver(repo, bq, rs, b2, hh)
	telegramSvc := dexnotify.NewService(chatRelay, dexPaymentResolver)
	anomalyNotifier := dexnotify.NewAnomalyNotifier(tgClient)
	if telegramStore.Enabled() && strings.TrimSpace(telegramStore.Get().WebhookURL) != "" {
		if err := tgClient.SetWebhook(ctx, telegramStore.Get().WebhookURL); err != nil {
			log.Printf("warning: telegram setWebhook: %v", err)
		}
	}
	// Without any webhook URL nothing would ever receive button presses, so the
	// taker becomes the bot's single getUpdates consumer and forwards the
	// fiat-controller's callbacks to it (telegram.OwnerOf). The poller starts
	// once the API server has its relay and settings wired (below).
	telegramUpdatePoller := telegram.NewUpdatePoller(func() (string, bool) {
		cfg := telegramStore.Get()
		pushpushURL, _ := pushpushWebhookURL.Load().(string)
		return cfg.Token, cfg.Token != "" && cfg.WebhookURL == "" && pushpushURL == ""
	}, db.NewTelegramUpdateOffsetRepository(database), apiServer.HandleTelegramUpdate, nil, nil)
	onTelegramSettingsChange := func(row db.TelegramSettings) {
		pushpushWebhookURL.Store(strings.TrimSpace(row.PushpushWebhookURL))
		telegramUpdatePoller.Reload()
	}
	startWorker(func() { chatRelay.Run(ctx) })
	startWorker(func() {
		startTelegramSettingsPoller(ctx, telegramSettingsRepo, telegramStore, chatRelay, anomalyNotifier, onTelegramSettingsChange)
	})

	startBisqWalletDecryption(ctx, startWorker, bisqAPIPassword, bq.EnsureWalletUnencrypted)

	var mostroManager *mostro.Manager
	if strings.TrimSpace(mostroMnemonic) != "" || strings.EqualFold(envOr("MOSTRO_ENABLED", "false"), "true") {
		encrypted, err := credentialcrypto.Encrypt(mostroMnemonic)
		if err != nil {
			log.Fatalf("encrypt Mostro mnemonic: %v", err)
		}
		mostroManager = &mostro.Manager{Mnemonic: mostroMnemonic, IdentityLabel: mostroIdentityLabel, EncryptedMnemonic: []byte(encrypted), Relays: mostroRelays, Store: repo, Enabled: strings.EqualFold(envOr("MOSTRO_ENABLED", "false"), "true"), AllowedNodes: splitCSV(envOr("MOSTRO_ALLOWED_NODES", "")), Privacy: strings.EqualFold(envOr("MOSTRO_PRIVACY_MODE", "false"), "true")}
	}
	var mostroTaker dexaccount.MostroTaker
	if mostroManager != nil {
		mostroTaker = mostroManager
	}
	hhEscrow := dexaccount.HodlHodlEscrowConfig{EncryptedSeed: hhEscrowSeed, PaymentPassword: hhEscrowPaymentPassword}
	dexTaker := dexaccount.NewTaker(repo, bq, hh, rs, mostroTaker).WithBisq2(b2).WithHodlHodlEscrow(hhEscrow)
	peachCache := newPeachClientCache(repo, db.NewPeachNonceGuard(database), peachBaseURL, peachNetwork, peachMnemonic)
	peachFactory := peachCache.Client
	var liveLNDClient atomic.Pointer[lnd.Client]
	peachReturnAddrFn := func(addrCtx context.Context) (string, error) {
		if peachReturnAddress != "" {
			return peachReturnAddress, nil
		}
		if client := liveLNDClient.Load(); client != nil {
			return client.NewAddress(addrCtx)
		}
		if primary, err := repo.GetPrimaryWalletAddress(); err == nil && primary != nil && strings.TrimSpace(primary.Address) != "" {
			return strings.TrimSpace(primary.Address), nil
		}
		return "", fmt.Errorf("LND wallet is not initialized and PEACH_RETURN_ADDRESS is not set")
	}
	dexTaker.WithPeachFactory(peachFactory).WithPeachReturnAddress(peachReturnAddrFn)
	dexPaymentResolver.WithPeachFactory(peachFactory)
	robosatsRegistry := robosats.RegistryFromOnions(robosats.DefaultCoordinatorURLs)
	if registry, err := robosats.LoadFederation(ctx, &http.Client{Timeout: 10 * time.Second}, robosatsRegistry, envOr("ROBOSATS_FEDERATION_URL", robosats.DefaultFederationURL)); err != nil {
		log.Printf("RoboSats federation unavailable; only configured coordinator IDs can be used: %v", err)
	} else {
		robosatsRegistry = registry
	}
	for _, id := range robosats.AddConfiguredCoordinators(robosatsRegistry, envOr("ROBOSATS_COORDINATORS", ""), robosatsURL) {
		log.Printf("RoboSats coordinator %q disabled due to invalid or conflicting configuration", id)
	}
	robosatsCoord := &robosats.Coordinator{
		Enabled:  strings.EqualFold(envOr("ROBOSATS_ENABLED", "false"), "true"),
		Store:    repo,
		Registry: robosatsRegistry,
		DialPinned: func(base, token string) (robosats.OrderAPI, error) {
			if strings.TrimSpace(base) == "" {
				return nil, fmt.Errorf("RoboSats saved coordinator URL missing")
			}
			return robosats.NewClient(robosats.Config{BaseURL: base, AuthToken: token, ProxyURL: torProxyURL}), nil
		},
		Dial: func(id, token string) (robosats.OrderAPI, error) {
			base := strings.TrimSpace(robosatsRegistry[id])
			if base == "" {
				return nil, fmt.Errorf("robosats: coordinator %q is not in the federation registry", id)
			}
			return robosats.NewClient(robosats.Config{BaseURL: base, AuthToken: token, ProxyURL: torProxyURL}), nil
		},
		Token: func(ctx context.Context, id int64) (string, error) {
			keys, err := repo.GetActiveAPIKeysForProvider(ctx, "Robosats")
			if err != nil {
				return "", err
			}
			for _, key := range keys {
				token := strings.TrimSpace(key.APIKey)
				if token == "" {
					continue
				}
				if id == 0 || int64(key.ID) == id {
					return token, nil
				}
			}
			return "", fmt.Errorf("robosats: robot credential %d is not active", id)
		},
	}
	dexTaker.WithRoboSats(robosatsCoord)
	dexPaymentResolver.WithRoboSatsCoordinator(robosatsCoord)
	dexPaymentResolver.WithRoboSatsDial(func(id, token string) (*robosats.Client, error) {
		api, err := robosatsCoord.Dial(id, token)
		if err != nil {
			return nil, err
		}
		client, ok := api.(*robosats.Client)
		if !ok {
			return nil, fmt.Errorf("robosats: coordinator dialer did not return a client")
		}
		return client, nil
	})
	// dexReleaser performs Stage-6 BTC release; dexReleaseWorker drains the webhook-fed
	// queue and runs the (idempotent) releases in the background.
	dexReleaser := dexaccount.NewReleaser(repo, bq, hh, robosatsCoord, hhEscrow)
	dexReleaser.WithMostro(mostroManager).WithBisq2(b2).WithPeachFactory(peachFactory).WithRawTxFetcher(btc)
	if mostroManager != nil {
		dexPaymentResolver.WithMostro(mostroManager)
	}
	// The worker also sweeps DexFiatHasArrived rows (start-up + every
	// DEX_RELEASE_SWEEP_INTERVAL) so a lost webhook or a restart cannot strand a
	// paid trade; after DEX_RELEASE_MAX_FAILURES failed jobs it parks the row for
	// review and alerts via Telegram. While no release could be sent because the
	// venue is unreachable it only alerts then and keeps retrying for a day.
	dexReleaseWorker := dexrelease.NewWorker(repo, dexReleaser).
		WithAnomalyNotifier(anomalyNotifier).
		WithSweepInterval(parseDexReleaseSweepInterval(envOr("DEX_RELEASE_SWEEP_INTERVAL", ""))).
		WithMaxFailures(int(envInt64Or("DEX_RELEASE_MAX_FAILURES", dexrelease.DefaultMaxFailures)))
	exchangeAccountHealth := accounthealth.NewChecker(repo, cexaccount.Config{
		HodlHodlBaseURL:       hhBaseURL,
		BinanceBaseURL:        binanceBaseURL,
		BinanceFuturesBaseURL: binanceFuturesBaseURL,
		KrakenBaseURL:         krakenBaseURL,
		KrakenFuturesBaseURL:  krakenFuturesBaseURL,
		CoinbaseBaseURL:       coinbaseBaseURL,
		CoinbaseINTXBaseURL:   envOr("COINBASE_INTX_API_BASE_URL", ""),
		RobosatsBaseURL:       robosatsURL,
		PeachBaseURL:          peachBaseURL,
		PeachNetwork:          peachNetwork,
		TorProxyURL:           torProxyURL,
	})
	cexAccountService := cexaccount.NewService(repo, cexaccount.Config{
		HodlHodlBaseURL:       hhBaseURL,
		BinanceBaseURL:        binanceBaseURL,
		BinanceFuturesBaseURL: binanceFuturesBaseURL,
		KrakenBaseURL:         krakenBaseURL,
		KrakenFuturesBaseURL:  krakenFuturesBaseURL,
		CoinbaseBaseURL:       coinbaseBaseURL,
		CoinbaseINTXBaseURL:   envOr("COINBASE_INTX_API_BASE_URL", ""),
		RobosatsBaseURL:       robosatsURL,
		PeachBaseURL:          peachBaseURL,
		PeachNetwork:          peachNetwork,
		TorProxyURL:           torProxyURL,
	}).WithCapabilities(capabilityStore)
	whitelistFetcher := pretrade.WhitelistFetcherFunc(func(ctx context.Context, provider string) ([]string, error) {
		addrs, err := cexAccountService.WithdrawalAddresses(ctx, provider)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, a := range addrs {
			if !a.Whitelisted {
				continue
			}
			// On multi-network exchanges (e.g. Binance), only BTC-network
			// addresses are valid for Bitcoin on-chain withdrawals.
			if net := strings.TrimSpace(a.Network); net != "" && !strings.EqualFold(net, "BTC") && !strings.EqualFold(net, "Bitcoin") {
				continue
			}
			out = append(out, a.Address)
		}
		return out, nil
	})
	preTradeChecker := pretrade.NewPreTradeChecker(
		pretrade.BalanceFetcherFunc(func(ctx context.Context, provider, currency string) (float64, error) {
			b, err := cexAccountService.Balances(ctx, provider)
			if err != nil {
				return 0, err
			}
			for _, e := range b.Fiat {
				if strings.EqualFold(e.Asset, currency) {
					return e.Available, nil
				}
			}
			return 0, nil
		}),
		whitelistFetcher,
		pretrade.PermissionCheckerFunc(func(ctx context.Context, provider string) (map[string]string, error) {
			canonical, err := cexaccount.CanonicalProvider(provider)
			if err != nil || !cexaccount.IsCEXProvider(canonical) {
				return nil, fmt.Errorf("unsupported CEX provider %q", provider)
			}
			keys, err := repo.GetActiveAPIKeysForProvider(ctx, canonical)
			if err != nil {
				return nil, err
			}
			results := make([]cexaccount.KeyPermissionResult, 0, len(keys))
			for _, key := range keys {
				var perms map[string]string
				if len(key.Permissions) > 0 {
					if err := json.Unmarshal(key.Permissions, &perms); err != nil {
						return nil, fmt.Errorf("decode cached permissions for key %d: %w", key.ID, err)
					}
				}
				result := cexaccount.KeyPermissionResult{KeyID: key.ID, Name: key.Name, Permissions: perms}
				if key.PermissionCheckError != nil {
					result.Error = *key.PermissionCheckError
				}
				results = append(results, result)
			}
			// Return the assessed map even when some permissions are missing so
			// BidChecker can require spot-only (hedgeless) or spot+hedge based on
			// trade mode / decoupled hedge venue.
			combined, err := cexaccount.AssessCEXPermissions(canonical, results)
			if len(combined) == 0 {
				return nil, err
			}
			return combined, nil
		}),
		pretrade.PaymentSetupFetcherFuncs{
			MethodFn: func(ctx context.Context, name string) (*pretrade.PaymentMethodSnapshot, error) {
				row, err := repo.GetPaymentMethodByName(ctx, name)
				if err != nil || row == nil {
					return nil, err
				}
				return paymentMethodSnapshot(row), nil
			},
			PickFn: func(ctx context.Context, names []string) (*pretrade.PaymentMethodSnapshot, error) {
				row, err := repo.PickPaymentMethod(ctx, names)
				if err != nil || row == nil {
					return nil, err
				}
				return paymentMethodSnapshot(row), nil
			},
			FiatFn: func(ctx context.Context, id int64) (*cexaccount.FiatAccountSnapshot, error) {
				acct, err := repo.GetAccountByID(ctx, id)
				if err != nil || acct == nil {
					return nil, err
				}
				return &pretrade.FiatAccountSnapshot{
					Provider:   acct.Provider,
					Email:      acct.Email,
					Phone:      acct.Phone,
					PaymentTag: acct.PaymentTag,
				}, nil
			},
			BankFn: func(ctx context.Context, accountID int64, currency string) (*cexaccount.BankAccountSnapshot, error) {
				row, err := repo.GetBankAccountForAccount(ctx, accountID, currency)
				if err != nil || row == nil {
					return nil, err
				}
				details, err := credentialcrypto.Decrypt(row.DetailsEncrypted)
				if err != nil {
					return nil, fmt.Errorf("decrypt bank account details: %w", err)
				}
				return &pretrade.BankAccountSnapshot{
					Scheme:   row.Scheme,
					Details:  pretrade.ParseBankAccountDetails([]byte(details)),
					IsActive: row.IsActive,
				}, nil
			},
		},
		repo,
	)
	preTradeChecker.SetCommunicationGateway(telegramStore)
	var boltzAPI *boltzlib.Api
	if boltzURL != "" {
		boltzAPI = &boltzlib.Api{URL: boltzURL, Client: http.Client{Timeout: 10 * time.Second}}
		preTradeChecker.SetSwapQuoteSource(swap.BoltzQuoteSource{API: boltzAPI})
	}
	preTradeChecker.SetFiatControllerChecker(cexaccount.NewHTTPFiatControllerChecker(
		fiatControllerURL,
		fiatControllerHeartbeatSecret,
		&http.Client{Timeout: 5 * time.Second},
	))
	preTradeChecker.SetReleaseWebhookToken(dexReleaseToken)
	if strings.TrimSpace(dexReleaseToken) == "" {
		slog.Error("DEX_RELEASE_WEBHOOK_TOKEN is not set: the dex-release webhook answers 503 and pre-trade checks will refuse to trade")
	}
	dexConnections := dexconnections.New(repo, bq, func(ctx context.Context) (dexconnections.HodlHodlInstructions, error) {
		// Read the current credentials each time so a key added in the
		// dashboard shows up here without a restart.
		client, err := hodlHodlClientFromDB(ctx, repo, hhBaseURL)
		if err != nil {
			return nil, err
		}
		return client, nil
	}).WithHodlHodlEscrowCheck(func() error {
		if strings.TrimSpace(hhEscrowSeed) == "" || strings.TrimSpace(hhEscrowPaymentPassword) == "" {
			return fmt.Errorf("HodlHodl escrow release secrets (HODLHODL_ESCROW_SEED / HODLHODL_ESCROW_PAYMENT_PASSWORD) are not configured")
		}
		if _, err := hhescrow.DecryptSeed(hhEscrowSeed, hhEscrowPaymentPassword); err != nil {
			return fmt.Errorf("HodlHodl escrow seed could not be decrypted with HODLHODL_ESCROW_PAYMENT_PASSWORD: %w", err)
		}
		return nil
	}).WithPeach(peachFactory)
	preTradeChecker.SetDexConnections(dexConnections)
	preTradeChecker.SetPaymentNotificationPolicy(preTradeSettingsRepo)
	preTradeChecker.SetHedgeMargin(cexAccountService)
	cexAccountService.WithPreTradeChecker(preTradeChecker)
	dexRelayWorker := dexrelay.NewWorker(repo, cexAccountService, btc, dexTaker, dexPaymentResolver).
		WithAnomalyNotifier(anomalyNotifier)
	lndHealthChecker := lndhealth.NewChecker(repo, nil).
		WithChainBackend(coreRPC)
	// hedgeStreamManager multiplexes each futures venue's live position feed to any
	// number of WebSocket subscribers. Each lazy source resolves the active database
	// credential when the first subscriber starts it.
	hedgeStreamManager := hedgestream.NewManager(map[string]hedgestream.SourceFunc{
		"kraken_futures": func(ctx context.Context) (<-chan cex.HedgePositionUpdate, error) {
			return cexAccountService.StreamHedgePositions(ctx, "kraken_futures")
		},
		"binance_futures": func(ctx context.Context) (<-chan cex.HedgePositionUpdate, error) {
			return cexAccountService.StreamHedgePositions(ctx, "binance_futures")
		},
		"coinbase_futures": func(ctx context.Context) (<-chan cex.HedgePositionUpdate, error) {
			return cexAccountService.StreamHedgePositions(ctx, "coinbase_futures")
		},
	})
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		seen := make(map[string]string, 3)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				active := hedgeStreamManager.ActiveVenues()
				if len(active) == 0 {
					clear(seen)
					continue
				}
				activeSet := make(map[string]bool, len(active))
				for _, venue := range active {
					activeSet[venue] = true
					inst := cexAccountService.ActiveHedgeInstrument(ctx, venue)
					if prev, ok := seen[venue]; ok && prev != "" && inst != "" && !strings.EqualFold(prev, inst) {
						log.Printf("hedgestream: active instrument for %s changed %s -> %s; restarting stream", venue, prev, inst)
						if err := hedgeStreamManager.Reset(venue); err != nil {
							log.Printf("hedgestream: reset %s failed: %v", venue, err)
						}
					}
					seen[venue] = inst
				}
				for venue := range seen {
					if !activeSet[venue] {
						delete(seen, venue)
					}
				}
			}
		}
	}()
	tradeFlow := tradeflow.New(cexAccountService, repo).
		WithTradeLimits(limits).
		WithDirectDestinationResolver(dexaccount.NewDirectResolver(bq)).
		WithChainConfirmationSource(btc).
		WithCapabilities(capabilityStore).
		WithAnomalyNotifier(anomalyNotifier)
	tradeFlow.WithRoboSats(robosatsCoord, limits.Enabled, dexRelayWorker.ProcessRoboSats, func(ctx context.Context, tx *db.Transaction) error {
		meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil {
			return err
		}
		ref := meta.ContractID()
		if ref == "" {
			return fmt.Errorf("RoboSats funded trade reference missing")
		}
		info, err := dexPaymentResolver.CaptureChatPayment(ctx, dexaccount.ChatRequest{Exchange: "robosats", OrderID: ref, ExpectedAmount: fmt.Sprintf("%.2f", tx.FiatAmount), ExpectedCurrency: tx.FiatCurrency, PaymentMethod: tx.PaymentMethod, TradeDirection: tx.ChatTradeDirection()})
		if err != nil {
			return err
		}
		// Persist CounterpartyPaymentInfo on a freshly reloaded row under the
		// execution lock so a slow Tor chat call cannot clobber a concurrent
		// status transition (such as operator ConfirmFiatReceived).
		unlock, lockErr := repo.LockExecution(ctx)
		if lockErr != nil {
			return lockErr
		}
		fresh, getErr := repo.GetTransaction(tx.ID)
		if getErr != nil {
			unlock()
			return getErr
		}
		fresh.CounterpartyPaymentInfo = info
		saveErr := repo.UpdateTransaction(fresh)
		unlock()
		if saveErr != nil {
			return saveErr
		}
		return telegramSvc.RegisterTradeChat(ctx, "robosats", ref)
	})
	tradeFlow.WithBisqStepDriver(&tradeflow.ProductionBisqStepDriver{
		TF:        tradeFlow,
		Bisq:      bq,
		Whitelist: whitelistFetcher,
		Payments:  dexPaymentResolver,
	})
	bisqExec := bisqexec.New(bq, repo, whitelistFetcher, tradeFlow).
		WithRouteQuoter(bisqexec.HTTPRouteQuoter{BaseURL: envOr("UNIFIED_API_INTERNAL_URL", "http://unified-api:5010"), Secret: internalAPISecret}).
		WithEnabled(limits.Enabled).
		WithWorkerEnabled(limits.WorkersEnabled).
		WithAnomalyNotifier(anomalyNotifier)
	if limits.WorkersEnabled {
		bisqExec.WithEnqueue(func(txID uint) {
			startWorker(func() {
				bisqExec.Execute(ctx, txID)
			})
		})
	}
	payoutDepth, depthErr := strconv.Atoi(envOr("BISQ_PAYOUT_CONFIRMATIONS", "1"))
	if depthErr != nil || payoutDepth < 1 {
		log.Print("invalid BISQ_PAYOUT_CONFIRMATIONS, deferring Bisq completion")
		payoutDepth = math.MaxInt
	}
	hc := healthcheck.NewHealthChecker(repo, btc, hh, tradeFlow).
		WithBisqPayoutConfirmations(payoutDepth).
		WithRecoveryGracePeriod(parseAccountHealthInterval(envOr("TRADEFLOW_RECOVERY_GRACE", "3m"))).
		WithBisqFiatEscalationDelay(bisqFiatEscalationDelay).
		WithFiatArrivedAlertAfter(fiatArrivedAlertAfter).
		WithPaymentResolver(dexPaymentResolver).
		WithMostro(mostroManager).
		WithTelegramRelay(telegramSvc, anomalyNotifier).
		WithBisq(bq).
		WithPeachFactory(peachFactory).
		WithHedgeCloser(cexAccountService)
	tradeFlow.WithSaleCheck(hc.SaleProblem)
	bisqExec.OnTaken = hc.AfterTake
	dexReleaseWorker.DeliverBisqEasy = dexRelayWorker.DeliverBisqEasy
	hc.BisqEasyConfirmed, hc.BisqEasyState = b2.BitcoinConfirmed, b2.TradeState
	hc.Wallet = func() healthcheck.WalletSource {
		if client := liveLNDClient.Load(); client != nil {
			return client
		}
		return nil
	}
	dexRelayWorker.OnTaken = hc.AfterTake
	if limits.WorkersEnabled {
		apiServer = apiServer.WithDexRelease(dexReleaseWorker, dexReleaseToken)
	}
	apiServer = apiServer.WithRepository(repo).
		WithVenuePolicy(venuePolicyFromEnv()).
		WithAccountHealth(exchangeAccountHealth).
		WithCapabilities(capabilityStore).
		WithCexAccount(cexAccountService).
		WithTradeFlow(tradeFlow).
		WithHedgeStream(hedgeStreamManager).
		WithLNDHealth(lndHealthChecker).
		WithBisqPayments(bq).
		WithBisqWallet(bq).
		WithBisqExec(bisqExec).
		WithDexConnections(dexConnections).
		WithServiceVersions(func(versionCtx context.Context) api.ServiceVersions {
			result := api.ServiceVersions{
				Bisq1: strings.TrimPrefix(envOr("BISQ_VERSION", ""), "v"),
				Bisq2: strings.TrimPrefix(envOr("BISQ2_VERSION", ""), "v"),
				LND:   strings.TrimPrefix(envOr("LND_VERSION", ""), "v"),
			}
			type versionResult struct{ service, version string }
			results := make(chan versionResult, 2)
			probe := func(service string, fetch func(context.Context) (string, error)) {
				go func() {
					probeCtx, cancel := context.WithTimeout(versionCtx, 3*time.Second)
					defer cancel()
					version, err := fetch(probeCtx)
					if err == nil {
						results <- versionResult{service: service, version: version}
					}
				}()
			}
			probe("bisq1", bq.Version)
			probe("bisq2", b2.Version)
			deadline := time.NewTimer(4 * time.Second)
			defer deadline.Stop()
			for remaining := 2; remaining > 0; {
				select {
				case item := <-results:
					if item.service == "bisq1" {
						result.Bisq1 = item.version
					} else {
						result.Bisq2 = item.version
					}
					remaining--
				case <-deadline.C:
					remaining = 0
				}
			}
			return result
		}).
		WithTelegramRelay(chatRelay).
		WithTelegramSettings(telegramSettingsRepo, telegramStore, anomalyNotifier).
		WithTelegramFiatForward(strings.TrimRight(fiatControllerURL, "/")+"/telegram-webhook", nil).
		OnTelegramConfigChange(onTelegramSettingsChange).
		WithTransactionalLiquiditySettings(transactionalLiquiditySettingsRepo).
		WithPreTradeSettings(preTradeSettingsRepo).
		WithManualFiatConfirmation(repo).
		WithParkedTrades(repo, hc).
		WithLSPChannelConfig(lspChannelConfigRepo).
		WithSubmarineSwapHistory(submarineSwapRepo).
		WithMagmaLSP(magmaCoordinator)
	startWorker(func() { telegramUpdatePoller.Run(ctx) })

	// lndInit creates (or restores) the LND wallet, auto-generating and storing an
	// encrypted password when the operator has not configured one. It persists the
	// generated seed + primary address + channel backup and injects the live client
	// into the running API server and health checker. It runs automatically at
	// startup via retryLNDInitialization, or on demand from the UI via
	// POST /api/lnd/wallet/init.
	var lndBackupOnce sync.Once
	var lndWorkersOnce sync.Once
	var lndInitStatusMu sync.RWMutex
	var lastLNDInitError string
	lndInit := func(reqCtx context.Context) (result api.LNDInitResult, err error) {
		defer func() {
			lndInitStatusMu.Lock()
			defer lndInitStatusMu.Unlock()
			if err != nil {
				lastLNDInitError = err.Error()
				startupState.SetLNDReady(false, "lnd_bootstrap", err)
				return
			}
			lastLNDInitError = ""
			startupState.SetLNDReady(true, "ready", nil)
		}()
		password, aezeed, err := repo.LNDWalletCredentials(reqCtx)
		if err != nil {
			return api.LNDInitResult{}, fmt.Errorf("load LND wallet credentials: %w", err)
		}
		if strings.TrimSpace(password) == "" {
			// No operator-configured password: generate one, store it encrypted,
			// and use it for wallet creation. It stays revealable via the
			// dexMonitor Accounts panel.
			generated, genErr := generateWalletPassword()
			if genErr != nil {
				return api.LNDInitResult{}, genErr
			}
			if err := repo.EnsureLNDWalletPassword(reqCtx, int64(lndAccount.ID), generated); err != nil {
				return api.LNDInitResult{}, fmt.Errorf("store generated LND wallet password: %w", err)
			}
			// Re-read so concurrent provisioning can never init the wallet with a
			// password that differs from the stored one.
			stored, _, credErr := repo.LNDWalletCredentials(reqCtx)
			if credErr != nil {
				return api.LNDInitResult{}, fmt.Errorf("reload LND wallet password after generation: %w", credErr)
			}
			if strings.TrimSpace(stored) == "" {
				return api.LNDInitResult{}, fmt.Errorf("generated LND wallet password was not persisted")
			}
			password = stored
			log.Println("generated LND wallet password and stored it encrypted in accounts.password (revealable via dexMonitor Accounts panel)")
		}
		cfg := mergeLNDInitConfig(fileInitCfg, aezeed)
		if strings.EqualFold(strings.TrimSpace(os.Getenv("LND_INIT_FRESH")), "true") {
			// Keep previously stored recovery material intact, but don't apply it
			// while deliberately initializing a separate, empty wallet.
			log.Println("LND fresh-wallet initialization requested; skipping stored seed and channel backup")
			cfg = lnd.InitConfig{}
		} else {
			cfg.ChannelBackupRestore, cfg.ChannelBackupRestoreCount = loadLNDChannelBackupRestoreInfo(reqCtx, repo, int64(lndAccount.ID))
		}
		cfg.CoreReadyURL = envOr("LND_BITCOIND_READY_URL", "")
		// Persist any newly generated aezeed into Postgres BEFORE InitWallet
		// creates wallet.db on disk.
		cfg.PersistGeneratedSeed = func(seedCtx context.Context, mnemonic string) error {
			if err := repo.EnsureLNDSeed(seedCtx, int64(lndAccount.ID), mnemonic); err != nil {
				return err
			}
			log.Println("LND aezeed generated and stored in database before wallet initialization")
			return nil
		}

		primaryAddress, lndClient, err := ensurePrimaryDepositAddress(
			reqCtx, repo, lndHost, lndTLSCertPath, lndMacaroonPath, password, cfg,
		)
		// A failed attempt is retried with a new client, so drop this connection.
		installed := false
		defer func() {
			if !installed {
				_ = lndClient.Close()
			}
		}()
		if err != nil {
			return api.LNDInitResult{}, err
		}
		if lndClient == nil {
			return api.LNDInitResult{}, fmt.Errorf("LND wallet client was not created: %w", api.ErrLNDConfigIncomplete)
		}

		if mnemonic := lndClient.GeneratedCipherSeedMnemonic(); mnemonic != "" {
			if err := repo.EnsureLNDSeed(reqCtx, int64(lndAccount.ID), mnemonic); err != nil {
				return api.LNDInitResult{}, fmt.Errorf("persist generated LND aezeed: %w", err)
			}
		}
		if err := persistLNDChannelBackup(reqCtx, repo, lndClient, int64(lndAccount.ID)); err != nil {
			return api.LNDInitResult{}, fmt.Errorf("persist LND channel backup: %w", err)
		}

		installed = true
		apiServer.WithLNDWallet(lndClient).WithLNDChannelBackupHook(func(hookCtx context.Context) {
			if err := lndClient.ExportChannelBackup(hookCtx); err != nil {
				log.Printf("warning: post-channel-change SCB export failed: %v", err)
				return
			}
			if err := persistLNDChannelBackup(hookCtx, repo, lndClient, int64(lndAccount.ID)); err != nil {
				log.Printf("warning: post-channel-change SCB persist failed: %v", err)
			}
		})
		magmaCoordinator.Wallet = func(context.Context) magma.LNDWallet { return lndClient }
		lndHealthChecker.SetClient(lndClient)
		takermetrics.SetLNDStatsSource(lndStatsFetcher(lndClient))
		preTradeChecker.SetWallet(pretrade.WalletSourceFunc(func(ctx context.Context) ([]string, error) {
			props, err := lndClient.ListWalletAddresses(ctx)
			if err != nil {
				return nil, err
			}
			addrs := make([]string, len(props))
			for i, p := range props {
				addrs[i] = p.Address
			}
			return addrs, nil
		}))
		preTradeChecker.SetBTCBalance(pretrade.BTCBalanceSourceFunc(func(ctx context.Context) (float64, error) {
			bal, err := lndClient.OnChainBalance(ctx)
			if err != nil {
				return 0, err
			}
			return float64(lnd.SpendableConfirmedSat(bal)) / 1e8, nil
		}))
		preTradeChecker.SetLightningBalance(pretrade.LightningBalanceSourceFuncs{
			OutboundFn: func(ctx context.Context) (float64, error) {
				channels, err := lndClient.ListChannels(ctx)
				if err != nil {
					return 0, err
				}
				outboundSat, _ := lsp.UsableChannelBalances(channels)
				return float64(outboundSat) / 1e8, nil
			},
			InboundFn: func(ctx context.Context) (float64, error) {
				channels, err := lndClient.ListChannels(ctx)
				if err != nil {
					return 0, err
				}
				_, inboundSat := lsp.UsableChannelBalances(channels)
				return float64(inboundSat) / 1e8, nil
			},
		})
		preTradeChecker.SetLightningChannels(pretrade.LightningChannelSourceFunc(func(ctx context.Context) (bool, error) {
			channels, err := lndClient.ListChannels(ctx)
			if err != nil {
				return false, err
			}
			for _, ch := range channels {
				if ch.Active {
					return true, nil
				}
			}
			return false, nil
		}))
		lspStatusSource := pretrade.LSPStatusSourceFunc(func(ctx context.Context) (lsp.Status, error) {
			cfg, err := lspChannelConfigRepo.Get(ctx)
			if err != nil {
				return lsp.Inspect(lsp.Config{}, nil), err
			}
			channels, err := lndClient.ListChannels(ctx)
			if err != nil {
				return lsp.Status{}, err
			}
			return lsp.Inspect(cfg, channels), nil
		})
		preTradeChecker.SetLSPStatus(lspStatusSource)
		preTradeChecker.SetLNDOnline(pretrade.LNDOnlineSourceFunc(func(ctx context.Context) error {
			if err := lndClient.HealthCheck(ctx); err != nil {
				return err
			}
			info, err := lndClient.NodeInfo(ctx)
			if err != nil {
				return fmt.Errorf("LND node info unavailable: %w", err)
			}
			if info == nil || !info.SyncedToChain {
				height := uint32(0)
				if info != nil {
					height = info.BlockHeight
				}
				return fmt.Errorf("LND is not synced to chain (block_height=%d)", height)
			}
			return nil
		}))
		cexAccountService.WithLND(lndClient)
		liveLNDClient.Store(lndClient)
		bisqExec.SetFeeEstimator(lndClient)
		if mostroManager != nil {
			mostroManager.Wallet = lndClient
		}
		robosatsCoord.Wallet = lndClient
		dexRelayWorker.SetLND(dexrelay.LNDAdapter{Client: lndClient})

		// The coordinator is embedded in taker-controller. It can reserve sufficient
		// existing outbound balance even without Boltz configured, but it cannot
		// initiate a swap until the URL and both operator fee ceilings are present.
		walletRuntime := lndBoltzRuntime{client: lndClient}
		coordinator := &swap.Coordinator{
			Wallet: lndClient,
			Store:  submarineSwapRepo,
			Sealer: swap.CredentialSealer{},
			FeeLimits: func(limitCtx context.Context) (int64, int64, error) {
				cfg, cfgErr := lspChannelConfigRepo.Get(limitCtx)
				if cfgErr != nil {
					return 0, 0, cfgErr
				}
				if !cfg.Enabled || cfg.MaxSwapFeeSat <= 0 || cfg.MaxSwapFeePPM <= 0 {
					return 0, 0, fmt.Errorf("submarine swaps require an enabled LSP channel and positive absolute and relative fee ceilings")
				}
				return cfg.MaxSwapFeeSat, cfg.MaxSwapFeePPM, nil
			},
			Revalidate: func(checkCtx context.Context, quote swap.Quote) error {
				cfg, cfgErr := lspChannelConfigRepo.Get(checkCtx)
				if cfgErr != nil {
					return cfgErr
				}
				channels, channelsErr := lndClient.ListChannels(checkCtx)
				if channelsErr != nil {
					return channelsErr
				}
				status := lsp.Inspect(cfg, channels)
				if !status.LSPHealthy {
					return fmt.Errorf("registered LSP channel unavailable: %s", status.Reason)
				}
				if err := status.CheckSwapLiquidity(quote.LightningOutputSat); err != nil {
					return err
				}
				if err := quote.Validate(time.Now(), cfg.MaxSwapFeeSat, cfg.MaxSwapFeePPM); err != nil {
					return err
				}
				balanceBTC, balanceErr := walletRuntime.ConfirmedOnChainBTC(checkCtx)
				if balanceErr != nil {
					return balanceErr
				}
				if confirmedSat := dexaccount.BTCToSats(balanceBTC); confirmedSat < quote.LockupAmountSat+quote.FundingTxFeeSat {
					return fmt.Errorf("confirmed LND on-chain balance changed: available %d sats, required %d sats", confirmedSat, quote.LockupAmountSat+quote.FundingTxFeeSat)
				}
				return nil
			},
			SatPerVByte: 2,
			OnStuck: func(alertCtx context.Context, rec swap.Record, age time.Duration) {
				detail := fmt.Sprintf("Swap %s is %s after %s (lockup %d sats, tx %s). Check it on Boltz and in submarine_swaps.", rec.ID, rec.State, age.Round(time.Minute), rec.LockupAmountSat, rec.LockupTxID)
				if notifyErr := anomalyNotifier.NotifyAnomaly(alertCtx, "boltz", fmt.Sprint(rec.TradeID), "Submarine swap stuck", detail); notifyErr != nil {
					log.Printf("Boltz stuck-swap alert: %v", notifyErr)
				}
				log.Printf("Boltz stuck swap: %s", detail)
			},
		}
		if boltzAPI != nil {
			refunder := swap.LibraryRefunder{API: boltzAPI, Recovery: submarineSwapRepo, Destination: walletRuntime, SatPerVByte: 2, FeeRate: walletRuntime.SwapFeeRate, Addresses: &sync.Map{}}
			quotes := swap.BoltzQuoteSource{API: boltzAPI, FeeRate: walletRuntime.SwapFeeRate}
			coordinator.Provider = swap.OfficialBoltzProvider{
				Quotes:   quotes,
				Invoices: walletRuntime,
				Refunder: refunder,
			}
			// Pre-trade previews now price the lockup at the live fee rate too.
			preTradeChecker.SetSwapQuoteSource(quotes)
		}
		liquidityExecutor := tradeflow.SwapExecutor{
			Coordinator: coordinator,
			Balance:     walletRuntime,
			Status:      lspStatusSource,
			LiquiditySource: func(srcCtx context.Context) (string, error) {
				settings, cfgErr := transactionalLiquiditySettingsRepo.Get(srcCtx)
				if cfgErr != nil {
					if errors.Is(cfgErr, db.ErrTransactionalLiquiditySettingsNotFound) {
						return pretrade.LightningLiquidityOwnChannels, nil
					}
					return "", cfgErr
				}
				return settings.LightningLiquiditySource, nil
			},
			OwnChannelsOutboundSat: func(chCtx context.Context) (int64, error) {
				channels, chErr := lndClient.ListChannels(chCtx)
				if chErr != nil {
					return 0, chErr
				}
				outboundSat, _ := lsp.UsableChannelBalances(channels)
				return outboundSat, nil
			},
		}
		tradeFlow.WithLiquidityExecutor(liquidityExecutor)
		dexRelayWorker.SetLiquidityExecutor(liquidityExecutor)
		if limits.WorkersEnabled {
			tradeFlow.WithHedgelessExecution(dexTaker, dexrelay.LNDAdapter{Client: lndClient})
		}
		// Event-driven SCB subscription + periodic backstop must outlive the request.
		lndBackupOnce.Do(func() {
			startWorker(func() { runLNDChannelBackupSubscription(ctx, repo, lndClient, int64(lndAccount.ID)) })
			startWorker(func() { runPeriodicLNDChannelBackup(ctx, lndBackupInterval, repo, lndClient, int64(lndAccount.ID)) })
		})
		lndWorkersOnce.Do(func() {
			if limits.WorkersEnabled {
				startWorker(func() { tradeFlow.RunRoboSatsWorker(ctx, 5*time.Second) })
			}
			lndHealthChecker.RunAndLog(ctx)
			startWorker(func() { lndHealthChecker.RunPeriodic(ctx, accountHealthInterval) })
			startWorker(func() { magmaCoordinator.RunPoller(ctx) })
			if boltzAPI != nil {
				// Re-checks unfinished swaps every 2 minutes: settles, retries
				// refunds and alerts on swaps stuck for over an hour.
				startWorker(func() { coordinator.RunRecovery(ctx, 2*time.Minute) })
			}
		})

		if primaryAddress != "" {
			log.Printf("primary CEX deposit address ready: %s", primaryAddress)
		}
		return api.LNDInitResult{PrimaryAddress: primaryAddress}, nil
	}
	lndHealthChecker.WithInitStatus(func() string {
		lndInitStatusMu.RLock()
		defer lndInitStatusMu.RUnlock()
		return strings.TrimSpace(lastLNDInitError)
	})
	apiServer = apiServer.WithLNDManagement(api.LNDManagement{
		Init: lndInit,
		StateProbe: func(probeCtx context.Context) (string, error) {
			return lnd.ProbeState(probeCtx, lndHost, lndTLSCertPath)
		},
		LastInitError: func() string {
			lndInitStatusMu.RLock()
			defer lndInitStatusMu.RUnlock()
			return lastLNDInitError
		},
	})
	startupState.SetDatabaseReady(true, "lnd_bootstrap", nil)

	// The supervisor provisions credentials (generating a wallet password when the
	// operator has not set one), then creates or restores the wallet. It retries
	// transient failures forever and stops on permanent misconfigurations.
	startWorker(func() { retryLNDInitialization(ctx, apiServer, startupState) })

	// ── Periodic healthcheck + dexrelay ─────────────────────────────────────────
	// Settlement/recovery workers stay active whenever ENABLE_AUTOMATED_TRADEFLOW_WORKERS
	// is true so operators can flip ENABLE_LIVE_TRADING=false (drain mode) to halt new
	// trades without stranding open positions, paid releases, or hedges.
	if limits.WorkersEnabled {
		startWorker(func() { dexReleaseWorker.Run(ctx) })
		startWorker(func() { hc.RunPeriodic(ctx, healthcheckInterval) })
		startWorker(func() { dexRelayWorker.RunPeriodic(ctx, healthcheckInterval) })
		startWorker(func() { tradeFlow.RunRefillWorker(ctx, healthcheckInterval) })
		startWorker(func() { bisqExec.RunPeriodic(ctx, healthcheckInterval) })
		if !limits.Enabled {
			if limits.MaxBTC <= 0 || limits.MaxTrades24h <= 0 || limits.MaxDailyLossCents <= 0 || limits.MaxTradeLossCents <= 0 || limits.MinProfitMinor <= 0 {
				log.Println("WARNING: new live trades blocked because exposure, profit or loss limits are missing or invalid; settlement and recovery workers remain active for existing exposure")
			} else {
				log.Println("new live trades paused (ENABLE_LIVE_TRADING=false); settlement and recovery workers remain active for drain mode")
			}
		}
	} else {
		log.Println("live trading and execution workers disabled; check ENABLE_AUTOMATED_TRADEFLOW_WORKERS, ENABLE_LIVE_TRADING, and exposure limits")
	}

	startWorker(func() { exchangeAccountHealth.RunPeriodic(ctx, accountHealthInterval) })
	<-ctx.Done()
	log.Println("shutdown signal received; draining HTTP server and background workers")
	waitForWorkers(&workerWG, 100*time.Second)
	db.Close(database)
}

func waitForWorkers(wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		log.Println("all HTTP handlers and background workers drained cleanly")
	case <-timer.C:
		log.Printf("warning: shutdown drain timed out after %s; closing database", timeout)
	}
}

// lndStatsFetcher adapts the live wallet client to the metrics LND collector. Wired
// here (not in metrics) because metrics must not import wallethub — wallethub pulls in
// the CEX connectors, which already record into metrics.
func lndStatsFetcher(client *lnd.Client) takermetrics.LNDStatsFunc {
	return func(ctx context.Context) takermetrics.LNDStats {
		var s takermetrics.LNDStats
		if err := client.HealthCheck(ctx); err != nil {
			return s
		}
		s.Up = true
		if info, err := client.NodeInfo(ctx); err == nil && info != nil {
			s.SyncedToChain = info.SyncedToChain
			s.SyncedToGraph = info.SyncedToGraph
			s.BlockHeight = float64(info.BlockHeight)
		}
		if channels, err := client.ListChannels(ctx); err == nil {
			for _, c := range channels {
				if c.Active {
					s.ChannelsActive++
				} else {
					s.ChannelsInactive++
				}
			}
		}
		if bal, err := client.OnChainBalance(ctx); err == nil {
			s.ConfirmedSat = float64(bal.ConfirmedBalance)
			s.UnconfirmedSat = float64(bal.UnconfirmedBalance)
		}
		if bal, err := client.ChannelBalance(ctx); err == nil {
			s.LocalSat = float64(bal.GetLocalBalance().GetSat())
			s.RemoteSat = float64(bal.GetRemoteBalance().GetSat())
		}
		return s
	}
}

// envOr returns the value of the environment variable key, or fallback if unset.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt64Or(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

// parseDexReleaseSweepInterval reads DEX_RELEASE_SWEEP_INTERVAL; empty, invalid
// or sub-10s values fall back to dexrelease.DefaultSweepInterval.
func parseDexReleaseSweepInterval(raw string) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d < 10*time.Second {
		if strings.TrimSpace(raw) != "" {
			log.Printf("DEX_RELEASE_SWEEP_INTERVAL %q invalid or below 10s; using %s", raw, dexrelease.DefaultSweepInterval)
		}
		return dexrelease.DefaultSweepInterval
	}
	return d
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

// connectDatabaseWithRetry makes dependency outages observable instead of
// turning them into controller restart loops. Local configuration/auth failures
// are still returned immediately because waiting cannot repair them.
func connectDatabaseWithRetry(ctx context.Context, databaseURL string, state *api.StartupState) (*gorm.DB, error) {
	return retryUntilReady(ctx, "database unavailable", time.Second, func() (*gorm.DB, error) {
		database, err := db.InitDB(databaseURL)
		if err == nil {
			// Publish readiness only after the repository and services are installed.
			state.SetDatabaseReady(false, "configuring_services", nil)
			log.Println("database dependency is ready")
			return database, nil
		}
		if nonRetryableDatabaseError(err) {
			state.SetDatabaseReady(false, "database_configuration_error", err)
			return nil, backoff.Permanent(err)
		}
		state.SetDatabaseReady(false, "waiting_for_database", err)
		return nil, err
	})
}

// retryUntilReady repeats op until it succeeds, returns a backoff.Permanent
// error or ctx ends. The wait doubles from initial up to 30 seconds.
func retryUntilReady[T any](ctx context.Context, failure string, initial time.Duration, op backoff.Operation[T]) (T, error) {
	return backoff.Retry(ctx, op,
		backoff.WithBackOff(&backoff.ExponentialBackOff{InitialInterval: initial, Multiplier: 2, MaxInterval: 30 * time.Second}),
		backoff.WithMaxElapsedTime(0),
		backoff.WithNotify(func(err error, wait time.Duration) {
			log.Printf("%s: %v; retrying in %s", failure, err, wait)
		}),
	)
}

func nonRetryableDatabaseError(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "password authentication failed") ||
		strings.Contains(message, "database does not exist") ||
		strings.Contains(message, "invalid dsn")
}

// retryLNDInitialization drives the LND wallet bootstrap loop. Transient
// failures (database or LND still coming up) are retried with capped exponential
// backoff; permanent misconfigurations stop the loop and surface through the
// startup state until the operator fixes them.
func retryLNDInitialization(ctx context.Context, server *api.Server, state *api.StartupState) {
	_, _ = retryUntilReady(ctx, "LND wallet bootstrap failed", time.Second, func() (struct{}, error) {
		state.SetLNDReady(false, "lnd_bootstrap", nil)
		result, err := server.InitializeLND(ctx)
		if err == nil {
			log.Printf("LND wallet bootstrap complete (primary address %s)", result.PrimaryAddress)
			return struct{}{}, nil
		}
		if isPermanentLNDInitError(err) {
			state.SetLNDReady(false, "lnd_bootstrap_failed", err)
			log.Printf("LND wallet bootstrap stopped: %s (fix the configuration and restart)", describePermanentLNDInitError(err))
			return struct{}{}, backoff.Permanent(err)
		}
		state.SetLNDReady(false, "waiting_for_lnd", err)
		return struct{}{}, err
	})
}

// resolveDatabaseURL picks the Postgres connection string.
//
// When POSTGRES_HOST is set, the URL is assembled from the individual
// POSTGRES_HOST / POSTGRES_PORT / POSTGRES_DB / POSTGRES_USER / POSTGRES_PASSWORD
// vars. This lets the deployment choose the network location (e.g. the docker
// bridge DNS name "postgres") without re-stating credentials: compose sets
// POSTGRES_HOST, the operator's .env supplies the rest.
//
// When POSTGRES_HOST is empty (e.g. a host-networked deployment relying on the
// .env's pre-built URL), DATABASE_URL is used as-is, preserving prior behavior.
func resolveDatabaseURL() string {
	host := os.Getenv("POSTGRES_HOST")
	if host == "" {
		return envOr("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/dexarb?sslmode=disable")
	}
	return fmt.Sprintf(
		"postgres://%s:%s@%s:%s/%s?sslmode=disable",
		envOr("POSTGRES_USER", "postgres"),
		envOr("POSTGRES_PASSWORD", "postgres"),
		host,
		envOr("POSTGRES_PORT", "5432"),
		envOr("POSTGRES_DB", "dexarb"),
	)
}

type exchangeAPIKeyRepo interface {
	GetActiveAPIKeysForProvider(ctx context.Context, provider string) ([]db.APIKey, error)
}

func hodlHodlCredentialsFromDB(ctx context.Context, repo exchangeAPIKeyRepo) (string, string, error) {
	keys, err := repo.GetActiveAPIKeysForProvider(ctx, "HodlHodl")
	if err != nil {
		return "", "", err
	}
	for _, key := range keys {
		apiKey := strings.TrimSpace(key.APIKey)
		signatureKey := strings.TrimSpace(key.APISecret)
		if apiKey != "" && signatureKey != "" {
			return apiKey, signatureKey, nil
		}
	}
	return "", "", fmt.Errorf("no active HodlHodl API credentials configured")
}

func hodlHodlClientFromDB(ctx context.Context, repo exchangeAPIKeyRepo, baseURL string) (*hodlhodl.Client, error) {
	apiKey, signatureKey, err := hodlHodlCredentialsFromDB(ctx, repo)
	if err != nil {
		return nil, err
	}
	return hodlhodl.NewClient(baseURL, apiKey).WithSignatureKey(signatureKey), nil
}

func robosatsAuthTokenFromDB(ctx context.Context, repo exchangeAPIKeyRepo) (string, error) {
	keys, err := repo.GetActiveAPIKeysForProvider(ctx, "Robosats")
	if err != nil {
		return "", err
	}
	for _, key := range keys {
		if token := strings.TrimSpace(key.APIKey); token != "" {
			return token, nil
		}
	}
	return "", nil
}

type peachCredRepo interface {
	GetLatestSeedForProvider(ctx context.Context, provider string) (string, error)
	GetActiveAPIKeysForProvider(ctx context.Context, provider string) ([]db.APIKey, error)
}

type peachClientCache struct {
	repo        peachCredRepo
	nonceGuard  peach.NonceUseGuard
	baseURL     string
	network     string
	envMnemonic string

	mu          sync.Mutex
	fingerprint string
	client      *peach.Client
}

func newPeachClientCache(repo peachCredRepo, nonceGuard peach.NonceUseGuard, baseURL, network, envMnemonic string) *peachClientCache {
	return &peachClientCache{
		repo:        repo,
		nonceGuard:  nonceGuard,
		baseURL:     strings.TrimSpace(baseURL),
		network:     strings.TrimSpace(network),
		envMnemonic: strings.TrimSpace(envMnemonic),
	}
}

func (p *peachClientCache) Client(ctx context.Context) (*peach.Client, error) {
	var mnemonic, pgpPriv, pgpPass string
	if p.repo != nil {
		if seed, err := p.repo.GetLatestSeedForProvider(ctx, "Peach"); err == nil && strings.TrimSpace(seed) != "" {
			mnemonic = strings.TrimSpace(seed)
		}
		if mnemonic == "" {
			if keys, err := p.repo.GetActiveAPIKeysForProvider(ctx, "Peach"); err == nil {
				for _, k := range keys {
					if m := strings.TrimSpace(k.APIKey); m != "" {
						mnemonic = m
						pgpPriv = strings.TrimSpace(k.APISecret)
						pgpPass = strings.TrimSpace(k.Passphrase)
						break
					}
				}
			}
		}
	}
	if mnemonic == "" {
		mnemonic = p.envMnemonic
	}
	if mnemonic == "" {
		return nil, fmt.Errorf("no Peach seed phrase is configured; add one under Trading Accounts → Peach Bitcoin (Seeds) or PEACH_MNEMONIC")
	}

	fp := p.baseURL + "\x00" + p.network + "\x00" + mnemonic + "\x00" + pgpPriv + "\x00" + pgpPass
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil && p.fingerprint == fp {
		return p.client, nil
	}
	net, err := peach.ParseNetwork(p.network)
	if err != nil {
		return nil, err
	}
	id, err := peach.NewIdentityFromMnemonic(mnemonic, peach.IdentityOptions{
		Network:              net,
		ArmoredPGPPrivateKey: pgpPriv,
		PGPPassphrase:        pgpPass,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize Peach identity: %w", err)
	}
	p.client = peach.NewClient(id, peach.ClientConfig{BaseURL: p.baseURL, NonceGuard: p.nonceGuard})
	p.fingerprint = fp
	return p.client, nil
}

func ensurePrimaryDepositAddress(
	ctx context.Context,
	repo *db.TransactionRepository,
	lndHost, tlsCertPath, macaroonPath, password string,
	initCfg lnd.InitConfig,
) (string, *lnd.Client, error) {
	if lndHost == "" || tlsCertPath == "" || macaroonPath == "" {
		log.Println("LND startup configuration incomplete; skipping primary wallet bootstrap")
		if existing, err := repo.GetPrimaryWalletAddress(); err == nil && existing.Address != "" {
			return existing.Address, nil, fmt.Errorf("%w (stored primary address %s reused)", api.ErrLNDConfigIncomplete, existing.Address)
		}
		return "", nil, api.ErrLNDConfigIncomplete
	}
	if strings.TrimSpace(password) == "" {
		return "", nil, fmt.Errorf("LND wallet password missing in accounts.password for provider %q", db.LNDAccountProvider)
	}

	log.Println("initializing LND wallet hub")
	if initCfg.HasRestoreSecret() {
		if err := initCfg.Validate(); err != nil {
			return "", nil, fmt.Errorf("%w: %v", api.ErrLNDRestoreSecretInvalid, err)
		}
	}
	client, err := lnd.New(ctx, lndHost, tlsCertPath, macaroonPath, password, initCfg)
	if err != nil {
		return "", nil, err
	}
	if existing, err := repo.GetPrimaryWalletAddress(); err == nil && existing.Address != "" {
		log.Printf("reusing stored primary wallet address %s", existing.Address)
		return existing.Address, client, nil
	}

	address, err := client.NewAddress(ctx)
	if err != nil {
		return "", client, err
	}

	record := &db.WalletAddress{
		Label:   "Primary",
		Address: address,
	}
	if err := repo.SaveWalletAddress(record); err != nil {
		return "", client, err
	}

	log.Printf("generated new primary wallet address %s", address)
	return address, client, nil
}

func parseAccountHealthInterval(raw string) time.Duration {
	if raw == "" {
		return 10 * time.Minute
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval <= 0 {
		return 10 * time.Minute
	}
	return interval
}

func parseDurationOr(raw string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return fallback
	}
	return d
}

func loadLNDInitConfig(
	seedMnemonicFile, aezeedPassphraseFile, recoveryWindowRaw string,
) (lnd.InitConfig, error) {
	cfg := lnd.InitConfig{}

	if path := strings.TrimSpace(seedMnemonicFile); path != "" {
		value, err := readSecretFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read LND_SEED_MNEMONIC_FILE: %w", err)
		}
		cfg.CipherSeedMnemonic = strings.Fields(value)
	}
	if path := strings.TrimSpace(aezeedPassphraseFile); path != "" {
		value, err := readSecretFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read LND_AEZEED_PASSPHRASE_FILE: %w", err)
		}
		cfg.AEZEEDPassphrase = value
	}
	if value := strings.TrimSpace(recoveryWindowRaw); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return cfg, fmt.Errorf("parse LND_RECOVERY_WINDOW: %w", err)
		}
		cfg.RecoveryWindow = int32(parsed)
	}
	return cfg, nil
}

func readSecretFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// startTelegramSettingsPoller watches the shared telegram_settings row for
// config_version changes and applies them at runtime: it rebuilds the store's
// client, pushes the new client to the chat relay and anomaly notifier, and
// re-registers the DEXTAKER webhook with Telegram when one is configured. This is
// the hot-reload path that lets the UI update bot credentials without a restart.
func startTelegramSettingsPoller(ctx context.Context, repo *db.TelegramSettingsRepository, store *telegram.Store, relay *telegram.ChatRelay, anomaly *dexnotify.AnomalyNotifier, onChange func(db.TelegramSettings)) {
	ticker := time.NewTicker(telegram.PollInterval)
	defer ticker.Stop()
	var lastVersion int64
	if v, err := repo.ConfigVersion(ctx); err == nil {
		lastVersion = v
	}
	apply := func() {
		row, err := repo.Get(ctx)
		if err != nil {
			if err != db.ErrTelegramSettingsNotFound {
				log.Printf("telegram poller: load settings: %v", err)
			}
			return
		}
		if row.ConfigVersion == lastVersion {
			return
		}
		lastVersion = row.ConfigVersion
		webhookURL := firstNonEmpty(row.DextakerWebhookURL, store.Get().WebhookURL)
		store.Set(telegram.Config{
			Token:      row.BotToken,
			ChatID:     row.ChatID,
			WebhookURL: webhookURL,
		})
		client := store.Client()
		if relay != nil {
			relay.SetClient(client)
		}
		if anomaly != nil {
			anomaly.SetClient(client)
		}
		if store.Enabled() && webhookURL != "" {
			if err := client.SetWebhook(ctx, webhookURL); err != nil {
				log.Printf("telegram poller: setWebhook: %v", err)
			}
		}
		if onChange != nil {
			onChange(row)
		}
		log.Printf("telegram settings reloaded (version=%d)", row.ConfigVersion)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			apply()
		}
	}
}

// Permanent wallet decryption is a separate operator decision. Supplying
// RPC credentials or enabling live execution must never imply consent.
func startBisqWalletDecryption(ctx context.Context, startWorker func(func()), password string, remove func(context.Context, string) (bool, error)) {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("BISQ_REMOVE_WALLET_ENCRYPTION_ON_STARTUP")), "true") {
		return
	}
	if strings.TrimSpace(password) == "" {
		log.Print("warning: skipping requested Bisq wallet decryption without a password")
		return
	}
	startWorker(func() {
		removed, err := backoff.Retry(ctx, func() (bool, error) {
			removed, err := remove(ctx, password)
			if err != nil && !strings.Contains(err.Error(), "wallet is not yet available") && !strings.Contains(err.Error(), "not yet initialized") {
				err = backoff.Permanent(err)
			}
			return removed, err
		},
			backoff.WithBackOff(backoff.NewConstantBackOff(15*time.Second)),
			backoff.WithMaxTries(60),
			backoff.WithMaxElapsedTime(0),
		)
		switch {
		case ctx.Err() != nil:
		case err != nil:
			log.Printf("warning: requested Bisq wallet encryption removal failed: %v", err)
		case removed:
			log.Printf("bisq wallet: removed wallet encryption at operator request")
		default:
			log.Printf("bisq wallet: verified unencrypted")
		}
	})
}

func venuePolicyFromEnv() api.VenuePolicy {
	enabled := func(key string) bool { return strings.EqualFold(strings.TrimSpace(os.Getenv(key)), "true") }
	return api.VenuePolicy{
		Enforce: true,
		AllowedDEX: map[string]bool{
			string(db.DexBisq):         true,
			string(db.DexRoboSats):     true,
			string(db.DexHodlHodl):     enabled("ENABLE_HODLHODL_EXECUTION"),
			string(db.DexMostro):       enabled("ENABLE_MOSTRO_EXECUTION"),
			string(db.DexPeachBitcoin): enabled("ENABLE_PEACH_EXECUTION"),
			string(db.DexBisq2):        enabled("ENABLE_BISQ2_EXECUTION"),
		},
		AllowedSpot: map[string]bool{
			"binance":  true,
			"kraken":   enabled("ENABLE_KRAKEN_EXECUTION"),
			"coinbase": enabled("ENABLE_COINBASE_EXECUTION"),
		},
		AllowedHedge: map[string]bool{
			"binance_futures":  true,
			"kraken_futures":   enabled("ENABLE_KRAKEN_FUTURES_EXECUTION"),
			"coinbase_futures": enabled("ENABLE_COINBASE_FUTURES_EXECUTION"),
		},
	}
}

// The local development override must never expose an operational wallet
// or a controller capable of releasing funds to unauthenticated requests.
func validateInternalAuth(secret string) error {
	if strings.TrimSpace(secret) == "change_me_internal_api_secret" {
		return fmt.Errorf("replace the sample INTERNAL_API_SECRET")
	}
	if strings.TrimSpace(secret) != "" {
		return nil
	}
	enabled := func(key string) bool { return strings.EqualFold(strings.TrimSpace(os.Getenv(key)), "true") }
	spend, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("MAX_MANUAL_WALLET_SATS")), 10, 64)
	if !enabled("ALLOW_INSECURE_INTERNAL") || enabled("ENABLE_AUTOMATED_TRADEFLOW_WORKERS") || enabled("ENABLE_LIVE_TRADING") || spend > 0 {
		return fmt.Errorf("INTERNAL_API_SECRET is required outside local development with trading, workers and manual spending disabled")
	}
	return nil
}

func tradeLimits() db.TradeLimits {
	enabled := func(key string) bool { return strings.EqualFold(strings.TrimSpace(os.Getenv(key)), "true") }
	cap, err := strconv.ParseFloat(envOr("MAX_TRADE_BTC", "0.001"), 64)
	count, countErr := strconv.Atoi(envOr("MAX_TRADES_24H", "3"))
	minorLimit := func(key string) int64 {
		n, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(key)), 10, 64)
		if err != nil || n < 1 || n > 1e14 {
			return 0
		}
		return n
	}
	minimum := minorLimit("MIN_TRADE_PROFIT_MINOR")
	single := minorLimit("MAX_TRADE_LOSS_EUR_CENTS")
	daily := minorLimit("MAX_LOSS_24H_EUR_CENTS")
	valid := err == nil && countErr == nil && cap > 0 && !math.IsInf(cap, 0) && count > 0
	// Keep settlement and recovery workers decoupled from exposure-limit
	// validity so a config typo fails new trade admission closed without
	// abandoning open hedges, pending BTC releases, or withdrawal recovery.
	workers := enabled("ENABLE_AUTOMATED_TRADEFLOW_WORKERS")
	if !valid {
		cap = 0
		count = 0
	}
	return db.TradeLimits{
		Enabled:           minimum > 0 && single > 0 && daily > 0 && valid && workers && enabled("ENABLE_LIVE_TRADING"),
		WorkersEnabled:    workers,
		MaxBTC:            cap,
		MaxTrades24h:      count,
		MinProfitMinor:    minimum,
		MaxTradeLossCents: single,
		MaxDailyLossCents: daily,
	}
}

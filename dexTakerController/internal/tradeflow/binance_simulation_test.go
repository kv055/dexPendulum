package tradeflow

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

type simulationKeys struct{}

func (simulationKeys) GetActiveAPIKeysForProvider(context.Context, string) ([]db.APIKey, error) {
	perms, _ := json.Marshal(map[string]string{cexaccount.PermSpotTrading: cexaccount.PermGranted, cexaccount.PermWithdraw: cexaccount.PermGranted, cexaccount.PermHedgePositions: cexaccount.PermGranted})
	return []db.APIKey{{APIKey: "simulation-key", APISecret: "simulation-secret", Permissions: perms}}, nil
}
func (simulationKeys) GetTransactionsByCEX(string) ([]db.Transaction, error) { return nil, nil }

// Keep real quantity normalization, exchange filters, order signing, margin,
// order submission and receipt parsing. No external wallet or exchange.
type simulatedBinance struct {
	*cexaccount.Service
	spots, hedges, withdrawals atomic.Int32
	limitCents                 atomic.Int64
	preparations               atomic.Int32
	hedgeQty                   atomic.Value
	// Set these before the first order. Zero values keep the normal behavior.
	fillShare, btcFeeRate                     float64
	rejectHedge, loseHedgeResponse, hideHedge bool
}

func (*simulatedBinance) Enabled() bool                       { return true }
func (*simulatedBinance) Check(context.Context, string) error { return nil }
func (*simulatedBinance) GetChatTemplate(context.Context, string, string) (string, error) {
	return "Simulated payment request", nil
}

// Wire the real bid policy to the same account service used for execution.
func (s *simulatedBinance) wirePreTrade() {
	c := pretrade.NewBidChecker(
		pretrade.BalanceFetcherFunc(func(context.Context, string, string) (float64, error) { return 2000, nil }),
		pretrade.WhitelistFetcherFunc(func(context.Context, string) ([]string, error) { return []string{"bc1qtest"}, nil }),
		pretrade.PermissionCheckerFunc(func(context.Context, string) (map[string]string, error) {
			return map[string]string{pretrade.PermSpotTrading: pretrade.PermGranted, pretrade.PermHedgePositions: pretrade.PermGranted}, nil
		}),
		pretrade.PaymentSetupFetcherFuncs{
			MethodFn: func(_ context.Context, name string) (*pretrade.PaymentMethodSnapshot, error) {
				id := int64(1)
				return &pretrade.PaymentMethodSnapshot{Name: name, Category: "Bank", IsActive: true, IsLinked: true, AccountID: &id}, nil
			},
			BankFn: func(context.Context, int64, string) (*pretrade.BankAccountSnapshot, error) {
				return &pretrade.BankAccountSnapshot{Scheme: "iban_bic", Details: map[string]string{"iban": "SIMULATED"}, IsActive: true}, nil
			},
		}, nil)
	balance := func(context.Context) (float64, error) { return .1, nil }
	c.SetBTCBalance(pretrade.BTCBalanceSourceFunc(balance))
	c.SetLightningBalance(pretrade.LightningBalanceSourceFuncs{OutboundFn: balance, InboundFn: balance})
	c.SetLightningChannels(pretrade.LightningChannelSourceFunc(func(context.Context) (bool, error) { return true, nil }))
	c.SetWallet(pretrade.WalletSourceFunc(func(context.Context) ([]string, error) { return []string{"bc1qtest"}, nil }))
	c.SetLNDOnline(pretrade.LNDOnlineSourceFunc(func(context.Context) error { return nil }))
	c.SetCommunicationGateway(s)
	c.SetFiatControllerChecker(s)
	c.SetChatTemplates(s)
	c.SetReleaseWebhookToken("simulation")
	c.SetHedgeMargin(s.Service)
	s.Service.WithPreTradeChecker(c)
}

func (s *simulatedBinance) WithdrawSpotToLND(_ context.Context, _ string, _ float64, addr, key string) (*lnd.WithdrawFromExchangeResult, error) {
	s.withdrawals.Add(1)
	return &lnd.WithdrawFromExchangeResult{WithdrawalID: "sim-wd", WalletAddress: addr, ClientRequestID: key}, nil
}

func simulateBinance(t *testing.T, ask float64, tick string, dropResponse bool) *simulatedBinance {
	t.Helper()
	return simulateBinanceWithBlock(t, ask, tick, dropResponse, "")
}

func simulateBinanceWithBlock(t *testing.T, ask float64, tick string, dropResponse bool, blockedAt string) *simulatedBinance {
	t.Helper()
	t.Setenv("BINANCE_SPOT_MAX_SLIPPAGE_PCT", "1.5")
	s := &simulatedBinance{}
	var executed atomic.Int64
	var postedID atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		respond := func(v any) {
			if err := json.NewEncoder(w).Encode(v); err != nil {
				t.Error(err)
			}
		}
		switch r.URL.Path {
		case "/api/v3/exchangeInfo":
			fmt.Fprintf(w, `{"symbols":[{"symbol":"BTCEUR","status":"TRADING","filters":[{"filterType":"LOT_SIZE","minQty":"0.00001","maxQty":"100","stepSize":"0.00001"},{"filterType":"PRICE_FILTER","tickSize":"%s"},{"filterType":"NOTIONAL","minNotional":"5"}]}]}`, tick)
		case "/sapi/v1/capital/config/getall":
			fmt.Fprint(w, `[{"coin":"BTC","withdrawAllEnable":true,"networkList":[{"network":"BTC","withdrawEnable":true,"busy":false,"withdrawMin":"0.0001","withdrawMax":"10","withdrawIntegerMultiple":"0.00000001","withdrawFee":"0.00001"}]}]`)
		case "/sapi/v1/localentity/questionnaire-requirements":
			fmt.Fprint(w, `{"questionnaireCountryCode":"NIL"}`)
		case "/api/v3/ticker/bookTicker":
			fmt.Fprintf(w, `{"symbol":"BTCEUR","askPrice":"%.2f","askQty":"2","bidPrice":"49000","bidQty":"1"}`, ask)
		case "/api/v3/order", "/api/v3/myTrades":
			if r.Method == http.MethodPost {
				s.spots.Add(1)
				postedID.Store(q.Get("newClientOrderId"))
				price, _ := strconv.ParseFloat(q.Get("price"), 64)
				amount, _ := strconv.ParseFloat(q.Get("quantity"), 64)
				if q.Get("type") != "LIMIT" || q.Get("timeInForce") != "IOC" || q.Get("side") != "BUY" || q.Get("newClientOrderId") == "" || price < ask || q.Get("signature") == "" {
					t.Error("expected signed, price-bounded IOC buy")
				}
				s.limitCents.Store(int64(math.Round(price * 100)))
				executed.Store(int64(math.Round(amount * 1e8)))
				if dropResponse {
					w.WriteHeader(http.StatusBadGateway)
					fmt.Fprint(w, `{"code":-1007,"msg":"response lost"}`)
					return
				}
			}
			amount := float64(executed.Load()) / 1e8
			ordered, status, commission, asset := amount, "FILLED", "0.00", "EUR"
			if s.fillShare > 0 { // An IOC order that ran out of depth expires partially filled.
				amount, status = math.Round(amount*s.fillShare*1e5)/1e5, "EXPIRED"
			}
			if s.btcFeeRate > 0 {
				commission, asset = fmt.Sprintf("%.8f", amount*s.btcFeeRate), "BTC"
			}
			fills := []map[string]any{{"price": fmt.Sprintf("%.2f", ask), "qty": fmt.Sprintf("%.8f", amount), "commission": commission, "commissionAsset": asset, "tradeId": 11, "isBuyer": true, "symbol": "BTCEUR", "orderId": 123, "id": 11}}
			if r.URL.Path == "/api/v3/myTrades" {
				respond(fills)
				return
			}
			respond(map[string]any{"symbol": "BTCEUR", "orderId": 123, "clientOrderId": postedID.Load(), "side": "BUY", "origQty": fmt.Sprintf("%.8f", ordered), "status": status, "executedQty": fmt.Sprintf("%.8f", amount), "cummulativeQuoteQty": fmt.Sprintf("%.8f", amount*ask), "fills": fills})
		case "/fapi/v1/positionSide/dual":
			fmt.Fprint(w, `{"dualSidePosition":false}`)
		case "/fapi/v1/multiAssetsMargin":
			fmt.Fprint(w, `{"multiAssetsMargin":false}`)
		case "/fapi/v1/exchangeInfo":
			fmt.Fprint(w, `{"symbols":[{"symbol":"BTCUSDT","status":"TRADING","filters":[{"filterType":"LOT_SIZE","minQty":"0.001","maxQty":"100","stepSize":"0.001"},{"filterType":"MIN_NOTIONAL","notional":"50"}]}]}`)
		case "/fapi/v1/premiumIndex":
			fmt.Fprint(w, `{"symbol":"BTCUSDT","markPrice":"60000"}`)
		case "/fapi/v3/balance":
			fmt.Fprint(w, `[{"asset":"USDT","availableBalance":"1000"}]`)
		case "/fapi/v3/positionRisk":
			if s.hedges.Load() == 0 {
				if blockedAt == "risk" {
					fmt.Fprint(w, `[{"symbol":"BTCUSDT","positionAmt":"0","openOrderInitialMargin":"22.0"}]`)
					return
				}
				fmt.Fprint(w, "[]")
			} else {
				fmt.Fprintf(w, `[{"symbol":"BTCUSDT","positionAmt":"-%s","entryPrice":"60000"}]`, s.hedgeQty.Load())
			}
		case "/api/v3/account":
			fmt.Fprint(w, `{"uid":4242,"canTrade":true,"canWithdraw":true,"canDeposit":true,"balances":[{"asset":"EUR","free":"10000","locked":"0"}]}`)
		case "/fapi/v1/openOrders", "/fapi/v1/openAlgoOrders":
			if q.Get("symbol") != "BTCUSDT" {
				t.Error("wrong symbol for open orders")
			}
			if blockedAt == r.URL.Path {
				fmt.Fprint(w, `[{"symbol":"BTCUSDT"}]`)
				return
			}
			fmt.Fprint(w, "[]")
		case "/fapi/v1/marginType":
			s.preparations.Add(1)
			if blockedAt == "margin" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"code":-4047,"msg":"Margin type cannot be changed if there exists open orders."}`)
				return
			}
			fmt.Fprint(w, `{"code":200,"msg":"success"}`)
		case "/fapi/v1/leverage":
			lev := q.Get("leverage")
			if blockedAt == "leverage" {
				lev = "100"
			}
			fmt.Fprintf(w, `{"symbol":"BTCUSDT","leverage":%s,"maxNotionalValue":"1000000"}`, lev)
		case "/fapi/v1/order":
			if blockedAt != "" && r.Method == http.MethodGet {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"code":-2013,"msg":"Order does not exist."}`)
				return
			}
			if r.Method == http.MethodPost {
				if s.rejectHedge {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"code":-2019,"msg":"Margin is insufficient."}`)
					return
				}
				s.hedgeQty.Store(q.Get("quantity"))
				s.hedges.Add(1)
				if s.loseHedgeResponse {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				if q.Get("symbol") != "BTCUSDT" || q.Get("side") != "SELL" {
					t.Error("wrong hedge")
				}
			}
			if s.hedges.Load() == 0 || (s.hideHedge && r.Method == http.MethodGet) {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"code":-2013,"msg":"Order does not exist."}`)
				return
			}
			fmt.Fprintf(w, `{"orderId":77,"clientOrderId":"tf-1-h1","symbol":"BTCUSDT","side":"SELL","status":"FILLED","executedQty":"%s"}`, s.hedgeQty.Load())
		default:
			t.Errorf("unexpected venue request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	s.Service = cexaccount.NewService(simulationKeys{}, cexaccount.Config{BinanceBaseURL: server.URL, BinanceFuturesBaseURL: server.URL})
	s.wirePreTrade()
	return s
}

func simulationOrder(t *testing.T) Order {
	t.Helper()
	for _, key := range []string{"MAX_TRADE_BTC", "MAX_HEDGE_BTC", "MAX_MARKET_BUY_BTC"} {
		t.Setenv(key, "0.02")
	}
	o := persistOrder()
	o.PaymentMethod = "SEPA"
	o.TradeMode = pretrade.TradeModeHedgefullSingleCollateral
	r := o.ResolvedRoute
	r.SnapshotRevision = 1
	r.CostInputs.ReferencePrice = 50000
	r.CostInputs.MinerFeeBTC = .000006
	r.CostInputs.SpotTakerFeeBTC = .00001
	r.TotalCostBTC = .0001
	r.NetPremiumPercent = .8
	o.FiatAmount = 509
	r.FiatAmount = o.FiatAmount
	o.CEXWithdrawalFeeBTC = .00001
	r.CEXWithdrawalFeeBTC = o.CEXWithdrawalFeeBTC
	return o
}

func TestBinanceSimulationRoboSats(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ask     float64
		tick    string
		wantBuy bool
	}{
		{"profitable", 50050, "0.01", true},
		{"1.2 percent rise erases 0.8 percent premium", 50600, "0.01", false},
		{"unknown price tick", 50000, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := simulationOrder(t)
			o.ResolvedRoute.Settlement = "onchain_swap"
			o.ResolvedRoute.NeedsLightning = true
			o.ResolvedRoute.RequiredBTCLiquidity = .0103
			o.RequiredBTCLiquidity = .0103
			o.RoutingFeeAllowanceSat = 30
			o.ResolvedRoute.RoutingFeeAllowanceSat = 30
			r, o := queuedRoboSats(t, o)
			svc := simulateBinance(t, tc.ask, tc.tick, false)
			tf := New(svc, r).WithTradeLimits(db.TradeLimits{MaxBTC: .02}).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
			err := tf.CheckFeasibility(t.Context(), o, &pretrade.Report{})
			if (err == nil) != tc.wantBuy || svc.spots.Load() != 0 || svc.preparations.Load() != 0 {
				t.Fatalf("preview err=%v, orders=%d", err, svc.spots.Load())
			}
			err = tf.runRoboSatsJob(t.Context(), r, r.job)
			if !tc.wantBuy {
				if svc.spots.Load()+svc.hedges.Load()+svc.withdrawals.Load() != 0 {
					t.Fatal("unprofitable or unbounded order submitted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.only(t).Status != db.StatusCexCryptoWithdrawalInitiated || svc.spots.Load() != 1 || svc.hedges.Load() != 1 || svc.withdrawals.Load() != 1 || svc.limitCents.Load() >= 5040000 {
				t.Fatalf("status=%s buys=%d hedges=%d withdrawals=%d limit=%d", r.only(t).Status, svc.spots.Load(), svc.hedges.Load(), svc.withdrawals.Load(), svc.limitCents.Load())
			}
		})
	}
}

func TestBinanceSimulationBisq(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost_response_%t", lost), func(t *testing.T) {
			o := simulationOrder(t)
			o.Dex = "bisq"
			o.BisqPlan = sampleBisqPlan()
			o.RequiredBTCLiquidity = .0116
			o.SecurityDepositBTC = .0015
			o.ResolvedRoute.Settlement = "onchain_direct"
			o.ResolvedRoute.RequiredCapital = 700
			o.RequiredCapital = 700
			o.BisqPlan.MaxCexFiatSpend = 701
			svc := simulateBinance(t, 49900, "0.01", lost)
			store := newFakeStore()
			tx := &db.Transaction{Dex: db.DexBisq, FiatCurrency: "EUR", Status: db.StatusCexTradeflowStarted}
			if err := store.CreateTransaction(tx); err != nil {
				t.Fatal(err)
			}
			o.TransactionID = tx.ID
			tf := New(svc, store).WithTradeLimits(db.TradeLimits{MaxBTC: .02}).WithChainConfirmationSource(&fakeBisqChainSource{})
			driver := &ProductionBisqStepDriver{TF: tf, Bisq: &fakeBisqDaemon{}, Whitelist: fakeBisqWhitelist{addrs: []string{o.BisqPlan.FundingAddress}}}
			tf.WithBisqStepDriver(driver)
			if err := tf.BindBisqOrder(t.Context(), &o); err != nil {
				t.Fatal(err)
			}
			ctx := cexaccount.WithRecordedSpot(t.Context(), o.SpotBinding)
			if err := tf.CheckFeasibility(t.Context(), o, nil); err != nil {
				t.Fatal(err)
			}
			if err := tf.BisqReady(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			var actions []db.BisqAction
			for _, kind := range []string{bisqActionPreTradeCheck, bisqActionSpotBuy, bisqActionOpenHedge, bisqActionCexWithdraw} {
				step, err := tf.NextBisqStep(t.Context(), o, actions)
				if err != nil || step == nil || step.Kind != kind {
					t.Fatalf("next %s: %v", kind, err)
				}
				receipt, err := step.Perform(ctx, kind)
				if err != nil {
					t.Fatalf("%s: %v", kind, err)
				}
				// A crash before the step was confirmed repeats the lookup, never the request.
				if kind != bisqActionPreTradeCheck {
					if receipt, err = step.Reconcile(ctx, db.BisqAction{Kind: kind, Request: step.Request}); err != nil {
						t.Fatalf("%s again: %v", kind, err)
					}
				}
				actions = append(actions, db.BisqAction{Kind: kind, Receipt: receipt, State: "confirmed"})
			}
			if svc.spots.Load() != 1 || svc.hedges.Load() != 1 || svc.withdrawals.Load() != 1 || svc.limitCents.Load() > 5000000 {
				t.Fatalf("buys=%d hedges=%d withdrawals=%d limit=%d", svc.spots.Load(), svc.hedges.Load(), svc.withdrawals.Load(), svc.limitCents.Load())
			}
		})
	}
}

func TestBinanceSimulationDefaultCaps(t *testing.T) {
	o := simulationOrder(t)
	for _, key := range []string{"MAX_TRADE_BTC", "MAX_HEDGE_BTC", "MAX_MARKET_BUY_BTC"} {
		t.Setenv(key, "")
	}
	o.BTCAmount = .001
	o.HedgeNotionalBTC = .001
	o.ResolvedRoute.BTCAmount = .001
	o.ResolvedRoute.HedgeNotional = .001
	o.ResolvedRoute.CostInputs.SpotTakerFeeBTC = .000001
	o.ResolvedRoute.FiatAmount = 55
	o.ResolvedRoute.TotalCostBTC = .00002
	svc := simulateBinance(t, 50000, "0.01", false)
	tf := New(svc, nil).WithTradeLimits(db.TradeLimits{MaxBTC: .001})
	if err := tf.CheckFeasibility(t.Context(), o, nil); err == nil || !strings.Contains(err.Error(), "no feasible") {
		t.Fatalf("incompatible limits: %v", err)
	}
	o.TradeMode = pretrade.TradeModeHedgelessDoubleCollateral
	o.BTCAmount = .0008
	o.RequiredBTCLiquidity = .0008
	o.HedgeNotionalBTC = 0
	o.HedgeVenue = ""
	o.ResolvedRoute.BTCAmount = o.BTCAmount
	o.ResolvedRoute.TradeMode = o.TradeMode
	if err := tf.CheckFeasibility(t.Context(), o, nil); err != nil {
		t.Fatalf("smaller hedgeless preview: %v", err)
	}
	if svc.spots.Load()+svc.hedges.Load()+svc.withdrawals.Load() != 0 {
		t.Fatal("preview moved money")
	}
}

// Simulate a pause after admission, either during preparation or while the
// connector is obtaining its final lot and price information.
type pausingBinance struct {
	*simulatedBinance
	repo      *roboMemory
	duringBuy bool
}

func (s pausingBinance) PrepareHedge(ctx context.Context, p pretrade.Params) error {
	err := s.simulatedBinance.PrepareHedge(ctx, p)
	if !s.duringBuy {
		s.repo.firstSpendErr = db.ErrNewTradesPaused
	}
	return err
}
func (s pausingBinance) MarketBuyBTC(ctx context.Context, qty float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	if s.duringBuy {
		s.repo.firstSpendErr = db.ErrNewTradesPaused
	}
	return s.simulatedBinance.MarketBuyBTC(ctx, qty, p)
}

func TestBinanceSimulationPauseBeforeFirstSpotSubmission(t *testing.T) {
	for _, duringBuy := range []bool{false, true} {
		t.Run(fmt.Sprintf("during_buy_%t", duringBuy), func(t *testing.T) {
			o := simulationOrder(t)
			o.ResolvedRoute.Settlement = "onchain_swap"
			o.ResolvedRoute.NeedsLightning = true
			o.ResolvedRoute.RequiredBTCLiquidity = .0103
			o.RequiredBTCLiquidity = .0103
			o.RoutingFeeAllowanceSat = 30
			o.ResolvedRoute.RoutingFeeAllowanceSat = 30
			r, _ := queuedRoboSats(t, o)
			svc := pausingBinance{simulateBinance(t, 50050, "0.01", false), r, duringBuy}
			tf := New(svc, r).WithTradeLimits(db.TradeLimits{MaxBTC: .02}).WithHedgelessExecution(&fakeHedgelessDEX{}, &fakeHedgelessWallet{}).WithRoboSats(&robosats.Coordinator{Store: r}, true, nil, nil)
			err := tf.runRoboSatsJob(t.Context(), r, r.job)
			if err != nil || svc.preparations.Load() == 0 || svc.spots.Load()+svc.hedges.Load()+svc.withdrawals.Load() != 0 || r.job.State != "done" || !r.only(t).TransactionComplete || !strings.Contains(r.job.LastError, db.ErrNewTradesPaused.Error()) {
				t.Fatalf("spots=%d hedges=%d withdrawals=%d state=%s detail=%q err=%v", svc.spots.Load(), svc.hedges.Load(), svc.withdrawals.Load(), r.job.State, r.job.LastError, err)
			}
		})
	}
}

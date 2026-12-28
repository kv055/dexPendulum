package tradeflow

import (
	"context"
	"math"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

type pinningCEXService struct {
	activeInst      string
	checkedInst     string
	openedInst      string
	queriedInst     string
	livePosInsts    []string
	flipAfterPre    bool
	flipAfterOpen   bool
	marginCheckInst string
}

func (p *pinningCEXService) ActiveHedgeInstrument(_ context.Context, _ string) string {
	return p.activeInst
}
func (p *pinningCEXService) PrepareHedge(context.Context, pretrade.Params) error { return nil }
func (p *pinningCEXService) CheckHedgeInstrument(_ context.Context, _ string, _ float64) error {
	return nil
}
func (p *pinningCEXService) CheckHedgeInstrumentFor(_ context.Context, _, inst string, _ float64) error {
	p.checkedInst = inst
	return nil
}
func (p *pinningCEXService) CheckSpotSize(float64) error { return nil }
func (p *pinningCEXService) CheckBinanceWithdrawal(context.Context, float64, float64, float64) error {
	return nil
}
func (p *pinningCEXService) PreTradeCheck(_ context.Context, params pretrade.Params) (*pretrade.Report, error) {
	p.marginCheckInst = params.HedgeInstrument
	if p.flipAfterPre {
		p.activeInst = "BTCUSDC" // Simulate operator flipping contract mid-trade!
	}
	return &pretrade.Report{OK: true, LNDWithdrawAddress: "bc1qwl", ResolvedPaymentMethod: "SEPA"}, nil
}
func (p *pinningCEXService) MarketBuyBTC(_ context.Context, btc float64, _ pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	return &cexaccount.SpotOrderResult{
		Provider: "binance", Pair: "BTCEUR", Side: "BUY", RequestedBTC: btc, OrderID: "s-1", Status: "filled",
		Execution: &cexaccount.ExecutionDetail{FilledBTC: btc, AverageRate: 65000, FilledFiat: btc * 65000, OrderStatus: "filled"},
	}, nil
}
func (p *pinningCEXService) OpenHedge(_ context.Context, venue, side string, btc, lev float64, cid string) (*cexaccount.HedgeOpenResult, error) {
	return p.OpenHedgeInstrument(context.Background(), venue, p.activeInst, side, btc, lev, cid)
}
func (p *pinningCEXService) OpenHedgeInstrument(_ context.Context, venue, inst, side string, btc, _ float64, cid string) (*cexaccount.HedgeOpenResult, error) {
	p.openedInst = inst
	if p.flipAfterOpen {
		p.activeInst = "BTCUSDC"
	}
	return &cexaccount.HedgeOpenResult{Venue: venue, Instrument: inst, Side: side, BTCNotional: btc, OrderID: "h-1", ClientOrderID: cid, Status: "filled"}, nil
}
func (p *pinningCEXService) QueryHedgeOrder(_ context.Context, venue, oid, cid string) (*cexaccount.HedgeOrderStatus, error) {
	return p.QueryHedgeOrderInstrument(context.Background(), venue, p.activeInst, oid, cid)
}
func (p *pinningCEXService) QueryHedgeOrderInstrument(_ context.Context, venue, inst, oid, cid string) (*cexaccount.HedgeOrderStatus, error) {
	p.queriedInst = inst
	return &cexaccount.HedgeOrderStatus{Venue: venue, Instrument: inst, OrderID: oid, ClientOrderID: cid, Side: "short", Status: "filled", FilledBTC: 0.001}, nil
}
func (p *pinningCEXService) LiveHedgePosition(_ context.Context, venue string) (*cexaccount.HedgeSnapshot, error) {
	return p.LiveHedgePositionForInstrument(context.Background(), venue, p.activeInst)
}
func (p *pinningCEXService) LiveHedgePositionForInstrument(_ context.Context, venue, inst string) (*cexaccount.HedgeSnapshot, error) {
	p.livePosInsts = append(p.livePosInsts, inst)
	if p.openedInst == "" {
		return &cexaccount.HedgeSnapshot{Venue: venue, Side: "flat", SizeBTC: 0}, nil
	}
	return &cexaccount.HedgeSnapshot{Venue: venue, Side: "short", SizeBTC: 0.001}, nil
}
func (p *pinningCEXService) WithdrawSpotToLND(_ context.Context, provider string, _ float64, addr, cid string) (*lnd.WithdrawFromExchangeResult, error) {
	return &lnd.WithdrawFromExchangeResult{Exchange: provider, WithdrawalID: "w-1", WalletAddress: addr, ClientRequestID: cid}, nil
}
func (p *pinningCEXService) WithdrawalAlreadySent(_ context.Context, _, _ string, _ float64, _ string, _ time.Duration) (*cexaccount.WithdrawalStatus, error) {
	return nil, nil
}

func TestTradeFlowPinsHedgeInstrumentAcrossMidTradePolicySwitch(t *testing.T) {
	svc := &pinningCEXService{activeInst: "BTCUSDT", flipAfterPre: true, flipAfterOpen: true}
	store := newFakeStore()
	tf := New(svc, store)
	order := Order{
		Provider: "binance", MarketSide: "bid", FiatCurrency: "EUR", BTCAmount: 0.001, RequiredCapital: 100,
		HedgeVenue: "binance_futures", HedgeSide: "short", HedgeNotionalBTC: 0.001, Leverage: 2,
		OfferID: "offer-1", Dex: "hodlhodl", PaymentMethod: "SEPA",
		TradeMode: cexaccount.TradeModeHedgefullSingleCollateral,
		ResolvedRoute: &ResolvedRoute{
			ConfigVersion: 1, Provider: "binance", MarketSide: "bid",
			TradeMode: cexaccount.TradeModeHedgefullSingleCollateral, Settlement: "onchain_hub",
			BTCAmount: 0.001, FiatCurrency: "EUR", RequiredCapital: 100,
			HedgeVenue: "binance_futures", HedgeSide: "short", HedgeNotional: 0.001, Leverage: 2,
		},
	}

	res, err := tf.Run(context.Background(), order)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Hedge == nil || res.Hedge.Instrument != "BTCUSDT" {
		t.Fatalf("hedge instrument = %+v, want BTCUSDT", res.Hedge)
	}
	if svc.checkedInst != "BTCUSDT" || svc.marginCheckInst != "BTCUSDT" || svc.openedInst != "BTCUSDT" || svc.queriedInst != "BTCUSDT" {
		t.Fatalf("instrument drifted mid-trade: checked=%q margin=%q opened=%q queried=%q", svc.checkedInst, svc.marginCheckInst, svc.openedInst, svc.queriedInst)
	}
	for i, inst := range svc.livePosInsts {
		if inst != "BTCUSDT" {
			t.Fatalf("livePosInsts[%d] = %q, want BTCUSDT", i, inst)
		}
	}
}

func (*pinningCEXService) PreviewSpotBuy(context.Context, float64, pretrade.Params) error { return nil }
func (*pinningCEXService) CheckHedgeSize(context.Context, string, string, float64, float64, float64) error {
	return nil
}

// Matches the 0.001 BTC futures lot used by the Binance simulation.
func (*pinningCEXService) HedgeSizeWithin(_ context.Context, _, _ string, maxBTC float64) (float64, error) {
	return math.Floor(maxBTC*1000+1e-8) / 1000, nil
}

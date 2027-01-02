package pretrade

import (
	"context"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/lsp"
	"dexTakerController/internal/swap"
	lnd "dexTakerController/internal/wallethub"
)

func TestLSPBidBlocksUncoveredReserveBeforeQuote(t *testing.T) {
	c := &BidChecker{}
	status := lsp.Inspect(lsp.Config{Enabled: true, ChannelPoint: "lsp:0", RemotePubkey: "peer"}, []*lnd.Channel{{
		Active: true, ChannelPoint: "lsp:0", RemotePubkey: "peer",
		LocalBalance: 0, RemoteBalance: 1000000, LocalChanReserveSat: 10000, CommitFee: 2500,
	}})
	c.SetLSPStatus(LSPStatusSourceFunc(func(context.Context) (lsp.Status, error) { return status, nil }))
	c.SetSwapQuoteSource(SwapQuoteSourceFunc(func(context.Context, int64) (swap.Quote, error) {
		t.Fatal("quoted a swap that cannot provide the requested spendable balance")
		return swap.Quote{}, nil
	}))
	for _, mode := range []string{TradeModeHedgelessDoubleCollateral, TradeModeHedgefullSingleCollateral} {
		var report Report
		err := c.checkLSPAndLiquidity(context.Background(), "bid", Params{TradeMode: mode, RequiredBTCLiquidity: .001, RoutingFeeAllowanceSat: 100}, &report)
		if err == nil || !strings.Contains(report.BlockingReason, "12500") || report.SwapRequired {
			t.Fatalf("%s: err=%v report=%+v", mode, err, report)
		}
	}
}

func TestLSPBidUsesExistingOutboundThenReportsSwapShortfall(t *testing.T) {
	c := &BidChecker{}
	c.SetLSPStatus(LSPStatusSourceFunc(func(context.Context) (lsp.Status, error) {
		return lsp.Status{LSPHealthy: true, UsableOutboundSat: 700, LSPInboundSat: 500, MaxSwapFeeSat: 100, MaxSwapFeePPM: 100000}, nil
	}))
	c.SetSwapQuoteSource(SwapQuoteSourceFunc(func(context.Context, int64) (swap.Quote, error) {
		return swap.Quote{LightningOutputSat: 400, LockupAmountSat: 430, ServiceFeeSat: 20, MinerFeeSat: 10, ExpiresAt: time.Now().Add(time.Minute)}, nil
	}))
	// This balance loses a fraction of a satoshi as a float. It must not lose a whole one.
	c.SetBTCBalance(BTCBalanceSourceFunc(func(context.Context) (float64, error) { return 0.00100002, nil }))
	r := Report{OK: true}
	err := c.checkLSPAndLiquidity(context.Background(), "bid", Params{RequiredBTCLiquidity: .00001, RoutingFeeAllowanceSat: 100}, &r)
	if err != nil || !r.SwapRequired || r.SwapShortfallSat != 400 || r.ConfirmedOnchainSat != 100_002 {
		t.Fatalf("err=%v report=%+v", err, r)
	}
}

func TestLSPAskRequiresRegisteredChannelAndNodeInbound(t *testing.T) {
	c := &BidChecker{}
	c.SetLSPStatus(LSPStatusSourceFunc(func(context.Context) (lsp.Status, error) {
		return lsp.Status{LSPHealthy: false, Reason: "registered LSP channel is absent or inactive"}, nil
	}))
	r := Report{OK: true}
	if err := c.checkLSPAndLiquidity(context.Background(), "ask", Params{RequiredBTCLiquidity: .00001}, &r); err == nil || r.BlockingReason == "" {
		t.Fatalf("want LSP block, got %+v", r)
	}
}

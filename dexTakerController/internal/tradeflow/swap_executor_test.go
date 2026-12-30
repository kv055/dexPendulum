package tradeflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"dexTakerController/internal/lsp"
	"dexTakerController/internal/pretrade"
	"dexTakerController/internal/swap"
	lnd "dexTakerController/internal/wallethub"
)

type fakeSwapReservationStore struct {
	reservedID     string
	reservedReqSat int64
	reservedAvail  int64
	releasedIDs    []string
}

func TestSwapExecutorPrepareOutboundBlocksUncoveredReserve(t *testing.T) {
	status := lsp.Inspect(lsp.Config{Enabled: true, ChannelPoint: "lsp:0", RemotePubkey: "peer", HeadroomSat: 100}, []lnd.Channel{{
		Active: true, ChannelPoint: "lsp:0", RemotePubkey: "peer",
		LocalBalance: "5000", RemoteBalance: "1000000", LocalChanReserveSat: "10000", CommitFee: "2500",
	}})
	exec := SwapExecutor{
		Status: pretrade.LSPStatusSourceFunc(func(context.Context) (lsp.Status, error) { return status, nil }),
		Balance: pretrade.BTCBalanceSourceFunc(func(context.Context) (float64, error) {
			t.Fatal("started swap execution with uncovered channel reserves")
			return 0, nil
		}),
		Coordinator: &swap.Coordinator{},
	}
	err := exec.PrepareOutbound(context.Background(), "relay-trade-12", 12, 100000, 100)
	if err == nil || !strings.Contains(err.Error(), "7600") {
		t.Fatalf("expected 7600 sats of uncovered reserve and headroom, got %v", err)
	}
}

func (s *fakeSwapReservationStore) Reserve(_ context.Context, id string, _ uint, reqOut, _, _, availOut, _, _ int64, _ time.Time) error {
	s.reservedID = id
	s.reservedReqSat = reqOut
	s.reservedAvail = availOut
	return nil
}
func (s *fakeSwapReservationStore) ReleaseReservation(_ context.Context, id string) error {
	s.releasedIDs = append(s.releasedIDs, id)
	return nil
}
func (s *fakeSwapReservationStore) FinalizeReservation(context.Context, string, time.Time) error {
	return nil
}
func (s *fakeSwapReservationStore) Create(context.Context, swap.Record, []byte) error { return nil }
func (s *fakeSwapReservationStore) MarkFundingPending(context.Context, string, string) error {
	return nil
}
func (s *fakeSwapReservationStore) MarkFunded(context.Context, string, string) error { return nil }
func (s *fakeSwapReservationStore) SetState(context.Context, string, string) error   { return nil }
func (s *fakeSwapReservationStore) Incomplete(context.Context) ([]swap.Record, error) {
	return nil, nil
}

type failingLSPStatus struct{ calls int }

func (f *failingLSPStatus) Status(context.Context) (lsp.Status, error) {
	f.calls++
	return lsp.Status{LSPHealthy: false, Reason: "no LSP channel configured"}, nil
}

func TestSwapExecutorPrepareOutboundOwnChannelsReservesWithoutLSP(t *testing.T) {
	store := &fakeSwapReservationStore{}
	lspStatus := &failingLSPStatus{}
	available := int64(150_000)
	exec := SwapExecutor{
		Coordinator: &swap.Coordinator{Store: store},
		Status:      lspStatus,
		LiquiditySource: func(context.Context) (string, error) {
			return pretrade.LightningLiquidityOwnChannels, nil
		},
		OwnChannelsOutboundSat: func(context.Context) (int64, error) {
			return available, nil
		},
	}

	if err := exec.PrepareOutbound(context.Background(), "relay-trade-9", 9, 100_000, 1_000); err != nil {
		t.Fatalf("PrepareOutbound own_channels failed: %v", err)
	}
	if lspStatus.calls != 0 {
		t.Fatalf("own_channels consulted LSP status %d times", lspStatus.calls)
	}
	if store.reservedID != "relay-trade-9" || store.reservedReqSat != 101_000 || store.reservedAvail != 150_000 {
		t.Fatalf("reservation = (%q, req=%d, avail=%d)", store.reservedID, store.reservedReqSat, store.reservedAvail)
	}

	available = 90_000
	err := exec.PrepareOutbound(context.Background(), "relay-trade-10", 10, 100_000, 1_000)
	if err == nil || !strings.Contains(err.Error(), "insufficient self-funded Lightning outbound liquidity") {
		t.Fatalf("expected insufficient outbound error, got %v", err)
	}
}

func TestSwapExecutorPrepareOutboundLSPChannelRequiresHealthyLSP(t *testing.T) {
	store := &fakeSwapReservationStore{}
	lspStatus := &failingLSPStatus{}
	exec := SwapExecutor{
		Coordinator: &swap.Coordinator{Store: store},
		Status:      lspStatus,
		LiquiditySource: func(context.Context) (string, error) {
			return pretrade.LightningLiquidityLSPChannel, nil
		},
		OwnChannelsOutboundSat: func(context.Context) (int64, error) {
			return 500_000, nil
		},
	}

	err := exec.PrepareOutbound(context.Background(), "relay-trade-11", 11, 100_000, 1_000)
	if err == nil || !strings.Contains(err.Error(), "registered LSP channel unavailable") {
		t.Fatalf("expected unhealthy LSP error, got %v", err)
	}
	if lspStatus.calls != 1 {
		t.Fatalf("lsp status calls = %d, want 1", lspStatus.calls)
	}
}

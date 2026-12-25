package lsp

import (
	"testing"

	lnd "dexTakerController/internal/wallethub"
)

func TestInspectRequiresExactSelectedActiveChannelButCountsOtherChannels(t *testing.T) {
	cfg := Config{Enabled: true, ChannelPoint: "funding:1", RemotePubkey: "03lsp", HeadroomSat: 100}
	channels := []lnd.Channel{
		{ChannelPoint: "funding:1", RemotePubkey: "03lsp", Active: true, LocalBalance: "1000", RemoteBalance: "900", LocalChanReserveSat: "100", CommitFee: "20", PendingHTLCs: []lnd.PendingHTLC{{Amount: "30"}}},
		{ChannelPoint: "other:0", RemotePubkey: "03other", Active: true, LocalBalance: "500", RemoteBalance: "700"},
		{ChannelPoint: "inactive:0", RemotePubkey: "03inactive", Active: false, LocalBalance: "999999", RemoteBalance: "999999"},
	}
	s := Inspect(cfg, channels)
	if !s.LSPHealthy {
		t.Fatalf("selected channel should be healthy: %#v", s)
	}
	if s.LSPOutboundSat != 750 || s.LSPInboundSat != 770 {
		t.Fatalf("LSP balances = %d/%d, want 750/770", s.LSPOutboundSat, s.LSPInboundSat)
	}
	if s.UsableOutboundSat != 1250 || s.UsableInboundSat != 1470 {
		t.Fatalf("node balances = %d/%d", s.UsableOutboundSat, s.UsableInboundSat)
	}
	if ApplyHeadroom(1350, cfg.HeadroomSat) != 1250 {
		t.Fatal("headroom should be applied once to node total")
	}
}

func TestInspectUnconfiguredDoesNotReportDisabled(t *testing.T) {
	got := Inspect(Config{}, nil)
	if got.Configured || got.Enabled || got.LSPHealthy {
		t.Fatalf("unconfigured status = %#v", got)
	}
	if got.Reason != "No LSP channel configured" {
		t.Fatalf("reason = %q, want unconfigured not disabled", got.Reason)
	}
}

func TestInspectRejectsSamePeerReplacementOrInactiveChannel(t *testing.T) {
	cfg := Config{Enabled: true, ChannelPoint: "expected:0", RemotePubkey: "03lsp"}
	for _, ch := range []lnd.Channel{{ChannelPoint: "replacement:0", RemotePubkey: "03lsp", Active: true}, {ChannelPoint: "expected:0", RemotePubkey: "03lsp", Active: false}} {
		if got := Inspect(cfg, []lnd.Channel{ch}); got.LSPHealthy {
			t.Fatalf("unexpected healthy LSP status: %#v", got)
		}
	}
}

func TestUsableChannelBalancesExcludesReservesCommitFeeHTLCsAndInactive(t *testing.T) {
	channels := []lnd.Channel{
		{
			Active:               true,
			LocalBalance:         "100000",
			LocalChanReserveSat:  "10000",
			CommitFee:            "2500",
			RemoteBalance:        "80000",
			RemoteChanReserveSat: "8000",
			PendingHTLCs:         []lnd.PendingHTLC{{Amount: "5000"}, {Amount: "2500"}},
		},
		{
			// Reserve + commit fee exceed local balance; must clamp to 0 instead of subtracting from other channels.
			Active:               true,
			LocalBalance:         "5000",
			LocalChanReserveSat:  "10000",
			CommitFee:            "1000",
			RemoteBalance:        "50000",
			RemoteChanReserveSat: "5000",
		},
		{
			// Inactive channel must be ignored completely.
			Active:        false,
			LocalBalance:  "500000",
			RemoteBalance: "500000",
		},
	}
	outbound, inbound := UsableChannelBalances(channels)
	// Channel 1: local 100000 - 10000 - 2500 - 7500 = 80000; remote 80000 - 8000 - 7500 = 64500
	// Channel 2: local clamped to 0; remote 50000 - 5000 = 45000
	if outbound != 80000 || inbound != 109500 {
		t.Fatalf("UsableChannelBalances = (%d, %d), want (80000, 109500)", outbound, inbound)
	}
}

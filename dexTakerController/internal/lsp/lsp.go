// Package lsp owns the operator-selected, long-lived LSP channel policy.
// It deliberately has no channel-open, channel-close, or renewal operation.
package lsp

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	lnd "dexTakerController/internal/wallethub"
)

// Config is the singleton operator configuration for a manually acquired LSP
// channel. Both identifiers are required to prevent a same-peer replacement
// channel from silently satisfying the health requirement.
type Config struct {
	ChannelPoint  string    `json:"channel_point"`
	RemotePubkey  string    `json:"remote_pubkey"`
	ProviderLabel string    `json:"provider_label"`
	Enabled       bool      `json:"enabled"`
	HeadroomSat   int64     `json:"headroom_sat"`
	MaxSwapFeeSat int64     `json:"max_swap_fee_sat"`
	MaxSwapFeePPM int64     `json:"max_swap_fee_ppm"`
	UpdatedAt     time.Time `json:"updated_at,omitempty"`
}

func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.ChannelPoint) == "" || strings.TrimSpace(c.RemotePubkey) == "" {
		return fmt.Errorf("channel_point and remote_pubkey are required when LSP channel is enabled")
	}
	if c.HeadroomSat < 0 || c.MaxSwapFeeSat < 0 || c.MaxSwapFeePPM < 0 {
		return fmt.Errorf("LSP amounts cannot be negative")
	}
	return nil
}

// Status separates the specifically registered channel health from node-wide
// usable balances. Unrelated active channels may add node liquidity but never
// make LSPHealthy true.
type Status struct {
	Configured        bool   `json:"configured"`
	Enabled           bool   `json:"enabled"`
	LSPHealthy        bool   `json:"lsp_healthy"`
	Reason            string `json:"reason,omitempty"`
	ChannelPoint      string `json:"channel_point,omitempty"`
	RemotePubkey      string `json:"remote_pubkey,omitempty"`
	ProviderLabel     string `json:"provider_label,omitempty"`
	LSPInboundSat     int64  `json:"lsp_inbound_sat"`
	LSPOutboundSat    int64  `json:"lsp_outbound_sat"`
	UsableInboundSat  int64  `json:"usable_inbound_sat"`
	UsableOutboundSat int64  `json:"usable_outbound_sat"`
	HeadroomSat       int64  `json:"headroom_sat"`
	MaxSwapFeeSat     int64  `json:"max_swap_fee_sat"`
	MaxSwapFeePPM     int64  `json:"max_swap_fee_ppm"`
	// Part of an incoming payment that would restore the selected channel's
	// reserve or node headroom before any new sats become spendable.
	swapDeficitSat int64
}

// Inspect matches the configured point and pubkey exactly (ignoring case),
// then calculates balances from active channels only. LND reserve, commitment
// fee and pending HTLC amounts are conservatively excluded.
func Inspect(cfg Config, channels []lnd.Channel) Status {
	s := Status{Enabled: cfg.Enabled, Configured: strings.TrimSpace(cfg.ChannelPoint) != "" && strings.TrimSpace(cfg.RemotePubkey) != "", ChannelPoint: cfg.ChannelPoint, RemotePubkey: cfg.RemotePubkey, ProviderLabel: cfg.ProviderLabel, HeadroomSat: cfg.HeadroomSat, MaxSwapFeeSat: cfg.MaxSwapFeeSat, MaxSwapFeePPM: cfg.MaxSwapFeePPM}
	if !cfg.Enabled {
		if !s.Configured {
			s.Reason = "No LSP channel configured"
			return s
		}
		s.Reason = "LSP channel is disabled"
		return s
	}
	if !s.Configured {
		s.Reason = "LSP channel is not configured"
		return s
	}
	for _, ch := range channels {
		if !ch.Active {
			continue
		}
		local, remote, deficit := usable(ch)
		s.UsableOutboundSat += local
		s.UsableInboundSat += remote
		if same(ch.ChannelPoint, cfg.ChannelPoint) && same(ch.RemotePubkey, cfg.RemotePubkey) {
			s.LSPHealthy = true
			s.LSPOutboundSat = local
			s.LSPInboundSat = remote
			s.swapDeficitSat = deficit
		}
	}
	s.swapDeficitSat += max(0, cfg.HeadroomSat-s.UsableOutboundSat)
	s.UsableOutboundSat = ApplyHeadroom(s.UsableOutboundSat, cfg.HeadroomSat)
	s.UsableInboundSat = ApplyHeadroom(s.UsableInboundSat, cfg.HeadroomSat)
	s.LSPOutboundSat = ApplyHeadroom(s.LSPOutboundSat, cfg.HeadroomSat)
	s.LSPInboundSat = ApplyHeadroom(s.LSPInboundSat, cfg.HeadroomSat)
	if !s.LSPHealthy {
		s.Reason = "registered LSP channel is absent or inactive"
	}
	return s
}

// CheckSwapLiquidity applies to a swap sized at the trade's exact outbound
// shortfall. Spending more than that to replenish reserves would draw extra
// wallet funds outside the trade budget.
func (s Status) CheckSwapLiquidity(outputSat int64) error {
	if s.swapDeficitSat > 0 {
		return fmt.Errorf("a %d sat swap would leave insufficient spendable outbound liquidity: cover %d sats of LSP reserve, commitment fees, pending HTLCs and node headroom before trading", outputSat, s.swapDeficitSat)
	}
	if s.LSPInboundSat < outputSat {
		return fmt.Errorf("insufficient registered LSP inbound liquidity for submarine swap: available %d sats, required %d sats", s.LSPInboundSat, outputSat)
	}
	return nil
}

// UsableChannelBalances sums conservative spendable outbound and inbound
// balances across all active channels, excluding channel reserves, commitment
// fees, and pending HTLC amounts.
func UsableChannelBalances(channels []lnd.Channel) (outboundSat, inboundSat int64) {
	for _, ch := range channels {
		if !ch.Active {
			continue
		}
		local, remote, _ := usable(ch)
		outboundSat += local
		inboundSat += remote
	}
	return outboundSat, inboundSat
}

func usable(ch lnd.Channel) (outbound, inbound, deficit int64) {
	held := pending(ch)
	local := sat(ch.LocalBalance) - sat(ch.LocalChanReserveSat) - sat(ch.CommitFee) - held
	remote := sat(ch.RemoteBalance) - sat(ch.RemoteChanReserveSat) - held
	return max(0, local), max(0, remote), max(0, -local)
}

func pending(ch lnd.Channel) int64 {
	var total int64
	for _, h := range ch.PendingHTLCs {
		total += sat(h.Amount)
	}
	return total
}
func sat(v string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if n < 0 {
		return 0
	}
	return n
}
func same(a, b string) bool { return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) }

// ApplyHeadroom removes configured safety headroom once from a node-wide total.
func ApplyHeadroom(sats, headroom int64) int64 {
	if sats <= headroom {
		return 0
	}
	return sats - headroom
}

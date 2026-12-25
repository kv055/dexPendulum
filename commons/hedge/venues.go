package hedge

import (
	"fmt"
	"strings"
	"time"
)

type Venue string

const (
	VenueKrakenFutures   Venue = "kraken_futures"
	VenueCoinbaseFutures Venue = "coinbase_futures"
	VenueBinanceFutures  Venue = "binance_futures"
)

type VenueProfile struct {
	Venue                 Venue
	Instrument            string
	MaxLeverage           float64
	MaintenanceMarginRate float64
	FallbackOpenFeeRate   float64
	FallbackCloseFeeRate  float64
	FallbackFundingRate   float64
}

// InstrumentOption describes one linear BTC perpetual contract selectable for a
// futures hedge venue.
type InstrumentOption struct {
	Symbol     string `json:"symbol"`
	QuoteAsset string `json:"quote_asset"`
	Label      string `json:"label"`
	IsDefault  bool   `json:"is_default,omitempty"`
}

// VenueForProvider maps a canonical CEX provider ID (e.g. "binance") to its
// paired futures hedge venue.
func VenueForProvider(providerID string) (Venue, bool) {
	switch strings.ToLower(strings.TrimSpace(providerID)) {
	case "binance", "binance_futures":
		return VenueBinanceFutures, true
	case "kraken", "kraken_futures":
		return VenueKrakenFutures, true
	case "coinbase", "coinbase_futures":
		return VenueCoinbaseFutures, true
	default:
		return "", false
	}
}

// SupportedInstruments returns the selectable linear BTC perpetual contracts
// for venue, with the default listed first.
func SupportedInstruments(venue Venue) []InstrumentOption {
	switch venue {
	case VenueBinanceFutures:
		return []InstrumentOption{
			{Symbol: "BTCUSDT", QuoteAsset: "USDT", Label: "BTC/USDT Perpetual (USD-M)", IsDefault: true},
			{Symbol: "BTCUSDC", QuoteAsset: "USDC", Label: "BTC/USDC Perpetual (USD-M, EEA/MiCA)"},
		}
	case VenueKrakenFutures:
		return []InstrumentOption{
			{Symbol: "PF_XBTUSD", QuoteAsset: "USD", Label: "BTC/USD Perpetual (Linear)", IsDefault: true},
			{Symbol: "PF_XBTEUR", QuoteAsset: "EUR", Label: "BTC/EUR Perpetual (Linear)"},
		}
	case VenueCoinbaseFutures:
		return []InstrumentOption{
			{Symbol: "BTC-PERP", QuoteAsset: "USDC", Label: "BTC-PERP Perpetual (INTX)", IsDefault: true},
		}
	default:
		return nil
	}
}

// DefaultInstrument returns the canonical default futures instrument for venue.
func DefaultInstrument(venue Venue) string {
	options := SupportedInstruments(venue)
	for _, opt := range options {
		if opt.IsDefault {
			return opt.Symbol
		}
	}
	if len(options) > 0 {
		return options[0].Symbol
	}
	if profile, err := DefaultVenueProfile(venue); err == nil {
		return profile.Instrument
	}
	return ""
}

// NormalizeInstrument validates raw against venue's supported instruments.
// An empty raw value returns the venue's default instrument.
func NormalizeInstrument(venue Venue, raw string) (InstrumentOption, error) {
	options := SupportedInstruments(venue)
	if len(options) == 0 {
		return InstrumentOption{}, fmt.Errorf("unsupported hedge venue %q", venue)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		for _, opt := range options {
			if opt.IsDefault {
				return opt, nil
			}
		}
		return options[0], nil
	}
	for _, opt := range options {
		if strings.EqualFold(opt.Symbol, trimmed) {
			return opt, nil
		}
	}
	allowed := make([]string, len(options))
	for i, opt := range options {
		allowed[i] = opt.Symbol
	}
	return InstrumentOption{}, fmt.Errorf("unsupported hedge instrument %q for %s (supported: %s)", raw, venue, strings.Join(allowed, ", "))
}

func defaultVenueProfiles() map[Venue]VenueProfile {
	cfg, err := loadHedgeConfig()
	if err != nil {
		return map[Venue]VenueProfile{
			VenueKrakenFutures: {
				Venue:                 VenueKrakenFutures,
				Instrument:            "PF_XBTUSD",
				MaxLeverage:           5,
				MaintenanceMarginRate: 0.01,
				FallbackOpenFeeRate:   0.0005,
				FallbackCloseFeeRate:  0.0005,
				FallbackFundingRate:   0.0001,
			},
			VenueCoinbaseFutures: {
				Venue:                 VenueCoinbaseFutures,
				Instrument:            "BTC-PERP",
				MaxLeverage:           10,
				MaintenanceMarginRate: 0.01,
				FallbackOpenFeeRate:   0.0006,
				FallbackCloseFeeRate:  0.0006,
				FallbackFundingRate:   0.0001,
			},
			VenueBinanceFutures: {
				Venue:                 VenueBinanceFutures,
				Instrument:            "BTCUSDT",
				MaxLeverage:           20,
				MaintenanceMarginRate: 0.004,
				FallbackOpenFeeRate:   0.0004,
				FallbackCloseFeeRate:  0.0004,
				FallbackFundingRate:   0.0001,
			},
		}
	}

	out := make(map[Venue]VenueProfile, len(cfg.Venues))
	for name, venueCfg := range cfg.Venues {
		profileVenue := Venue(name)
		out[profileVenue] = VenueProfile{
			Venue:                 profileVenue,
			Instrument:            venueCfg.Instrument,
			MaxLeverage:           venueCfg.MaxLeverage,
			MaintenanceMarginRate: venueCfg.MaintenanceMarginRate,
			FallbackOpenFeeRate:   venueCfg.FallbackOpenFeeRate,
			FallbackCloseFeeRate:  venueCfg.FallbackCloseFeeRate,
			FallbackFundingRate:   venueCfg.FallbackFundingRate,
		}
	}
	return out
}

func DefaultVenueProfile(venue Venue) (VenueProfile, error) {
	profile, ok := defaultVenueProfiles()[venue]
	if !ok {
		return VenueProfile{}, fmt.Errorf("unsupported hedge venue %q", venue)
	}
	return profile, nil
}

func DefaultVenueProfileByName(name string) (VenueProfile, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "kraken", "kraken_futures", "kraken futures":
		return DefaultVenueProfile(VenueKrakenFutures)
	case "coinbase", "coinbase_futures", "coinbase futures":
		return DefaultVenueProfile(VenueCoinbaseFutures)
	case "binance", "binance_futures", "binance futures":
		return DefaultVenueProfile(VenueBinanceFutures)
	default:
		return VenueProfile{}, fmt.Errorf("unsupported hedge venue %q", name)
	}
}

// ApplyVenueProfile copies the hardcoded venue defaults into the optimizer config.
// This keeps venue selection outside the optimizer while removing the need to
// source leverage caps, maintenance margin, or standard symbols elsewhere.
func ApplyVenueProfile(cfg Config, profile VenueProfile) Config {
	cfg.MaxLeverage = profile.MaxLeverage
	cfg.MaintenanceMarginRate = profile.MaintenanceMarginRate
	return cfg
}

func venueFundingInterval(venue Venue) time.Duration {
	cfg, err := loadHedgeConfig()
	if err == nil {
		if v, ok := cfg.Venues[string(venue)]; ok && v.FundingIntervalHours > 0 {
			return time.Duration(v.FundingIntervalHours * float64(time.Hour))
		}
	}
	switch venue {
	case VenueKrakenFutures:
		return 4 * time.Hour
	case VenueCoinbaseFutures, VenueBinanceFutures:
		return 8 * time.Hour
	}
	return 0
}

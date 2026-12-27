package swap

import (
	"context"
	"fmt"
	"math"
	"time"

	boltz "github.com/BoltzExchange/boltz-client/v2/pkg/boltz"
)

const (
	// DefaultSatPerVByte is used only when no live fee estimator is wired
	// (read-only pre-trade previews before LND is unlocked).
	DefaultSatPerVByte int64 = 2
	// LockupTxVBytes is a conservative lockup-transaction size: two wallet
	// inputs plus the Taproot lockup output and change (~1 input is ~155 vB).
	// The wallet must prove the signed fee fits this budget before publish.
	LockupTxVBytes int64 = 220
	// MaxSatPerVByte rejects absurd estimator output before any funds move.
	MaxSatPerVByte int64 = 500
)

// FeeRateSource returns a current on-chain fee rate in sat/vB.
type FeeRateSource func(context.Context) (int64, error)

// BoltzQuoteSource uses the official Boltz Client Go library. The controller
// never calls Boltz REST endpoints itself.
type BoltzQuoteSource struct {
	API         *boltz.Api
	Lifetime    time.Duration
	SatPerVByte int64
	// FeeRate, when set, prices the lockup transaction at the live network
	// rate. An estimator failure fails the quote closed.
	FeeRate FeeRateSource
}

func (b BoltzQuoteSource) fundingRate(ctx context.Context) (int64, error) {
	if b.FeeRate == nil {
		if b.SatPerVByte > 0 {
			return b.SatPerVByte, nil
		}
		return DefaultSatPerVByte, nil
	}
	rate, err := b.FeeRate(ctx)
	if err != nil {
		return 0, fmt.Errorf("estimate lockup fee rate: %w", err)
	}
	if rate <= 0 || rate > MaxSatPerVByte {
		return 0, fmt.Errorf("lockup fee rate %d sat/vB is outside 1..%d", rate, MaxSatPerVByte)
	}
	return rate, nil
}

func (b BoltzQuoteSource) Quote(ctx context.Context, outputSat int64) (Quote, error) {
	if b.API == nil {
		return Quote{}, fmt.Errorf("boltz API client is not configured")
	}
	if err := ctx.Err(); err != nil {
		return Quote{}, err
	}
	pairs, err := b.API.GetSubmarinePairs()
	if err != nil {
		return Quote{}, err
	}
	to, ok := pairs[boltz.CurrencyBtc]
	if !ok {
		return Quote{}, fmt.Errorf("boltz BTC submarine pair is unavailable")
	}
	pair, ok := to[boltz.CurrencyBtc]
	if !ok {
		return Quote{}, fmt.Errorf("boltz BTC/BTC submarine pair is unavailable")
	}
	if outputSat < int64(pair.Limits.Minimal) || outputSat > int64(pair.Limits.Maximal) {
		return Quote{}, fmt.Errorf("boltz amount is outside pair limits")
	}
	rate, err := b.fundingRate(ctx)
	if err != nil {
		return Quote{}, err
	}
	service := int64(math.Ceil(float64(outputSat) * pair.Fees.Percentage / 100))
	lockup := outputSat + service + int64(pair.Fees.MinerFees)
	life := b.Lifetime
	if life <= 0 {
		life = 2 * time.Minute
	}
	return Quote{
		LightningOutputSat: outputSat,
		LockupAmountSat:    lockup,
		ServiceFeeSat:      service,
		MinerFeeSat:        int64(pair.Fees.MinerFees),
		FundingTxFeeSat:    rate * LockupTxVBytes,
		FundingSatPerVByte: rate,
		ExpiresAt:          time.Now().Add(life),
	}, nil
}

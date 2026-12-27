package cexaccount

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"dexTakerController/internal/db"
)

// SpotBinding contains only non-secret identifiers and the fee ceiling from
// the admitted order. Never choose a different key while resuming a trade.
type SpotBinding struct {
	Provider         string `json:"provider"`
	SpotKey          string `json:"spot_key_fingerprint"`
	WithdrawalKey    string `json:"withdrawal_key_fingerprint"`
	MaxNetworkFeeSat uint64 `json:"max_network_fee_sat"`
}

type spotBindingKey struct{}

func WithSpotBinding(ctx context.Context, binding *SpotBinding) context.Context {
	if binding == nil {
		return ctx
	}
	return context.WithValue(ctx, spotBindingKey{}, *binding)
}

// Recovery must never fall back to the currently preferred account for
// historical trades predating the credential snapshot.
func WithRecordedSpot(ctx context.Context, b *SpotBinding) context.Context {
	if b == nil {
		b = &SpotBinding{}
	}
	return WithSpotBinding(ctx, b)
}

func (s *Service) BindSpot(ctx context.Context, rawProvider string, maxFeeBTC float64) (*SpotBinding, error) {
	fee, err := withdrawalSats(maxFeeBTC)
	if err != nil {
		return nil, err
	}
	provider, spot, err := s.spotAPIKeyFor(ctx, rawProvider, PermSpotTrading)
	if err != nil {
		return nil, err
	}
	_, withdraw, err := s.spotAPIKeyFor(ctx, provider, PermWithdraw)
	if err != nil {
		return nil, err
	}
	if !keyGrantsPermission(spot, PermSpotTrading) || !keyGrantsPermission(withdraw, PermWithdraw) {
		return nil, errors.New("explicit spot and withdrawal permissions required")
	}
	b := &SpotBinding{Provider: provider, SpotKey: db.APIKeyFingerprint(spot.APIKey), WithdrawalKey: db.APIKeyFingerprint(withdraw.APIKey), MaxNetworkFeeSat: fee}
	if b.SpotKey != b.WithdrawalKey {
		if provider != "Binance" {
			return nil, errors.New("cannot establish common ownership of separate spot and withdrawal keys")
		}
		uid, _, err := s.probeFuturesAccountIdentity(ctx, "binance_futures", spot)
		if err != nil || uid == "" {
			return nil, errors.New("cannot verify Binance spot account")
		}
		other, _, err := s.probeFuturesAccountIdentity(ctx, "binance_futures", withdraw)
		if err != nil || uid != other {
			return nil, errors.New("Binance spot and withdrawal keys must belong to the same verified account")
		}
	}
	return b, nil
}

func (s *Service) boundKey(ctx context.Context, raw, permission string, b SpotBinding) (string, db.APIKey, error) {
	provider, err := CanonicalProvider(raw)
	if err != nil || b.Provider != provider {
		return "", db.APIKey{}, errors.New("trade credential provider changed")
	}
	fp := b.SpotKey
	if permission == PermWithdraw {
		fp = b.WithdrawalKey
	}
	keys, err := s.repo.GetActiveAPIKeysForProvider(ctx, provider)
	if err != nil {
		return "", db.APIKey{}, err
	}
	for _, key := range keys {
		if fp != "" && db.APIKeyFingerprint(key.APIKey) == fp && strings.TrimSpace(key.APISecret) != "" && keyGrantsPermission(key, permission) {
			return provider, key, nil
		}
	}
	return "", db.APIKey{}, fmt.Errorf("pinned %s key unavailable or missing %s permission", provider, permission)
}

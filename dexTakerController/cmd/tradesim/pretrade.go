//go:build tradesim

package main

import (
	"context"
	"errors"
	"strings"

	"dexTakerController/internal/pretrade"
)

// Keep the production policy and substitute only its account and service reads.
func (v *venue) bidChecker() *pretrade.BidChecker {
	checker := pretrade.NewBidChecker(
		pretrade.BalanceFetcherFunc(func(_ context.Context, provider, currency string) (float64, error) {
			if !strings.EqualFold(provider, "kraken") || currency != "EUR" {
				return 0, errors.New("account missing")
			}
			return euros(v.Balances.CashCents), nil
		}),
		pretrade.WhitelistFetcherFunc(func(context.Context, string) ([]string, error) { return []string{poolAddress}, nil }),
		pretrade.PermissionCheckerFunc(func(context.Context, string) (map[string]string, error) {
			return map[string]string{pretrade.PermSpotTrading: pretrade.PermGranted, pretrade.PermHedgePositions: pretrade.PermGranted}, nil
		}),
		pretrade.PaymentSetupFetcherFuncs{
			MethodFn: func(_ context.Context, name string) (*pretrade.PaymentMethodSnapshot, error) {
				if name != "SEPA" {
					return nil, nil
				}
				id := int64(1)
				return &pretrade.PaymentMethodSnapshot{Name: name, Category: "Bank", IsActive: true, IsLinked: true, AccountID: &id}, nil
			},
			BankFn: func(context.Context, int64, string) (*pretrade.BankAccountSnapshot, error) {
				return &pretrade.BankAccountSnapshot{Scheme: "iban_bic", Details: map[string]string{"iban": "SIMULATED"}, IsActive: true}, nil
			},
		}, nil)
	checker.SetWallet(pretrade.WalletSourceFunc(func(context.Context) ([]string, error) { return []string{poolAddress}, nil }))
	checker.SetBTCBalance(pretrade.BTCBalanceSourceFunc(func(context.Context) (float64, error) { return btc(v.Balances.PoolSat), nil }))
	checker.SetLNDOnline(pretrade.LNDOnlineSourceFunc(func(context.Context) error { return nil }))
	checker.SetCommunicationGateway(v)
	checker.SetFiatControllerChecker(v)
	checker.SetReleaseWebhookToken("simulation")
	return checker
}

func (*venue) Enabled() bool { return true }
func (*venue) Check(_ context.Context, method string) error {
	if method != "SEPA" {
		return errors.New("unknown payment method")
	}
	return nil
}

package cexaccount

import (
	"context"
	"strings"
	"testing"
)

func TestFiatControllerServiceFailsWithoutReleaseWebhookToken(t *testing.T) {
	for _, tc := range []struct {
		name   string
		token  string
		wantOK bool
	}{
		{"token set", "shared-secret", true},
		{"token empty", "  ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestChecker(
				func() (float64, error) { return 1000, nil },
				func() ([]string, error) { return []string{"bc1qwalletaddr"}, nil },
				okPerms,
				func() ([]string, error) { return []string{"bc1qwalletaddr"}, nil },
				okPaymentSetup(),
			)
			c.SetReleaseWebhookToken(tc.token)
			report := c.Run(context.Background(), PreTradeParams{
				Provider: "kraken", FiatCurrency: "EUR", RequiredCapital: 500, PaymentMethod: "Revolut",
			})
			service := paymentCheckNamed(t, report, "fiat_controller_service")
			if report.OK != tc.wantOK || service.Passed != tc.wantOK {
				t.Fatalf("report.OK=%v service.Passed=%v, want %v (%s)", report.OK, service.Passed, tc.wantOK, service.Message)
			}
			if !tc.wantOK && !strings.Contains(service.Message, "DEX_RELEASE_WEBHOOK_TOKEN") {
				t.Fatalf("message = %q, want it to name DEX_RELEASE_WEBHOOK_TOKEN", service.Message)
			}
		})
	}
}

package cexaccount

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dexTakerController/internal/pretrade"
)

type fakeNotificationPolicy struct {
	required bool
	err      error
}

func (f fakeNotificationPolicy) PaymentNotificationsRequired(context.Context) (bool, error) {
	return f.required, f.err
}

func runNotificationCheck(t *testing.T, fiat FiatControllerChecker, policy pretrade.PaymentNotificationPolicy) (Report, CheckResult, error) {
	t.Helper()
	c := newTestChecker(
		func() (float64, error) { return 1000, nil },
		func() ([]string, error) { return []string{"bc1qwalletaddr"}, nil },
		okPerms,
		func() ([]string, error) { return []string{"bc1qwalletaddr"}, nil },
		okPaymentSetup(),
	)
	c.SetFiatControllerChecker(fiat)
	if policy != nil {
		c.SetPaymentNotificationPolicy(policy)
	}
	params := PreTradeParams{Provider: "kraken", FiatCurrency: "EUR", RequiredCapital: 500, PaymentMethod: "Revolut"}
	report := c.Run(context.Background(), params)
	return report, paymentCheckNamed(t, report, "fiat_controller"), c.RunAll(context.Background(), params)
}

var errPhoneSilent = errors.New("no phone heartbeat since 2026-10-05")

func TestNotificationCheckBlocksWhenRequired(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy pretrade.PaymentNotificationPolicy
	}{
		{"no policy wired", nil},
		{"switch on", fakeNotificationPolicy{required: true}},
		{"setting unreadable fails closed", fakeNotificationPolicy{required: false, err: errors.New("db down")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, chk, runAllErr := runNotificationCheck(t, fakeFiatControllerChecker{err: errPhoneSilent}, tc.policy)
			if report.OK {
				t.Fatal("report.OK = true, want false while notifications are required and failing")
			}
			if chk.Passed || chk.Status != pretrade.CheckStatusFailed || !chk.Blocking() {
				t.Fatalf("check = %+v, want blocking failure", chk)
			}
			if runAllErr == nil || !strings.Contains(runAllErr.Error(), "no phone heartbeat") {
				t.Fatalf("RunAll error = %v, want the notification failure", runAllErr)
			}
		})
	}
}

func TestNotificationCheckPassesWhenRequiredAndHealthy(t *testing.T) {
	report, chk, runAllErr := runNotificationCheck(t, fakeFiatControllerChecker{}, fakeNotificationPolicy{required: true})
	if !report.OK || runAllErr != nil {
		t.Fatalf("report.OK=%v RunAll=%v, want pass", report.OK, runAllErr)
	}
	if !chk.Passed || chk.Status != pretrade.CheckStatusPassed {
		t.Fatalf("check = %+v, want passed", chk)
	}
}

func TestNotificationCheckSkippedWhenSwitchedOff(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fiat      FiatControllerChecker
		wantState string
	}{
		{"channels failing", fakeFiatControllerChecker{err: errPhoneSilent}, "no phone heartbeat"},
		{"channels healthy", fakeFiatControllerChecker{}, "currently healthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, chk, runAllErr := runNotificationCheck(t, tc.fiat, fakeNotificationPolicy{required: false})
			if chk.Passed {
				t.Fatalf("skipped check reported as passed: %+v", chk)
			}
			if chk.Status != pretrade.CheckStatusSkipped || chk.Blocking() {
				t.Fatalf("check = %+v, want non-blocking skipped", chk)
			}
			if !strings.Contains(chk.Message, "not required") || !strings.Contains(chk.Message, tc.wantState) {
				t.Fatalf("message = %q, want the warning and channel state", chk.Message)
			}
			if !report.OK || runAllErr != nil {
				t.Fatalf("report.OK=%v RunAll=%v, want the trade allowed", report.OK, runAllErr)
			}
		})
	}
}

func TestEveryCheckCarriesAStatus(t *testing.T) {
	report, _, _ := runNotificationCheck(t, fakeFiatControllerChecker{}, nil)
	for _, chk := range report.Checks {
		want := pretrade.CheckStatusFailed
		if chk.Passed {
			want = pretrade.CheckStatusPassed
		}
		if chk.Status != want {
			t.Errorf("check %q status = %q, want %q", chk.Name, chk.Status, want)
		}
	}
}

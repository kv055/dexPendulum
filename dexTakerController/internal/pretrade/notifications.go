package pretrade

import (
	"context"
	"fmt"
	"log"
	"strings"
)

// Check result statuses. Passed stays the wire-compatible boolean; Status adds
// the third state "skipped": the check did not pass, but an operator setting
// made it non-blocking, so the UI renders it as a warning instead of a failure.
const (
	CheckStatusPassed  = "passed"
	CheckStatusFailed  = "failed"
	CheckStatusSkipped = "skipped"
)

const paymentNotificationsCheckName = "fiat_controller"

// Blocking reports whether this result must stop the trade.
func (r CheckResult) Blocking() bool {
	return !r.Passed && r.Status != CheckStatusSkipped
}

// PaymentNotificationPolicy reports whether the Taker Controller requires
// working payment-notification channels before it trades. The operator can
// turn the requirement off while the phone app is silent; fiat arrival is then
// confirmed manually from the transactions log.
type PaymentNotificationPolicy interface {
	PaymentNotificationsRequired(ctx context.Context) (bool, error)
}

// SetPaymentNotificationPolicy injects the operator setting. Without a policy
// the notification check always blocks on failure (the safe default).
func (c *BidChecker) SetPaymentNotificationPolicy(policy PaymentNotificationPolicy) {
	c.walletMu.Lock()
	c.notificationPolicy = policy
	c.walletMu.Unlock()
}

// paymentNotificationsRequired fails closed: an unreadable setting keeps the
// requirement on.
func (c *BidChecker) paymentNotificationsRequired(ctx context.Context) bool {
	c.walletMu.RLock()
	policy := c.notificationPolicy
	c.walletMu.RUnlock()
	if policy == nil {
		return true
	}
	required, err := policy.PaymentNotificationsRequired(ctx)
	if err != nil {
		log.Printf("pre-trade: reading the payment-notification requirement failed, keeping it on: %v", err)
		return true
	}
	return required
}

// paymentNotificationResult runs the notification-channel check. With the
// requirement switched off the result is "skipped" (never "passed") and does
// not block the trade.
func (c *BidChecker) paymentNotificationResult(ctx context.Context, paymentMethod string) CheckResult {
	res := CheckResult{Name: paymentNotificationsCheckName, Label: "Payment notification channels", Passed: true, Status: CheckStatusPassed}
	err := c.checkFiatControllerNotifications(ctx, paymentMethod)
	if c.paymentNotificationsRequired(ctx) {
		if err != nil {
			res.Passed = false
			res.Status = CheckStatusFailed
			res.Message = err.Error()
		}
		return res
	}
	state := "channels are currently healthy"
	if err != nil {
		state = "current channel state: " + strings.TrimSpace(err.Error())
	}
	res.Passed = false
	res.Status = CheckStatusSkipped
	res.Message = fmt.Sprintf(
		"Skipped: payment notifications are not required (Taker Controller setting). Fiat arrival may have to be confirmed manually in the transactions log; %s.",
		state,
	)
	return res
}

// fillCheckStatuses gives every result an explicit status derived from Passed
// when the check itself did not set one.
func fillCheckStatuses(report *Report) {
	for i := range report.Checks {
		if report.Checks[i].Status != "" {
			continue
		}
		if report.Checks[i].Passed {
			report.Checks[i].Status = CheckStatusPassed
		} else {
			report.Checks[i].Status = CheckStatusFailed
		}
	}
}

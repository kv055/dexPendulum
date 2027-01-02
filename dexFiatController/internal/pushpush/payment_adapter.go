package pushpush

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"dexFiatController/internal/paymentevents"
)

// PaymentEvent is an alias retained for pending audit structures and tests.
type PaymentEvent = paymentevents.PaymentEvent

// PaymentSignal converts a transport-level push notification into the neutral
// source output consumed by paymentingestion. It does not classify, persist,
// match, escalate, or release the signal.
func PaymentSignal(n Notification, raw []byte, sourceEventID string, received time.Time, auditID int64) paymentevents.InboundSignal {
	amountMinor, currency := n.amountMinorAndCurrency()
	// The phone sends placeholders it cannot fill in literally, e.g.
	// "{not_timestamp}". Every payment would then share one ID and all but the
	// first be dropped as duplicates, so fall back to the notification itself.
	sourceEventID = strings.TrimSpace(sourceEventID)
	if sourceEventID == "" || strings.ContainsAny(sourceEventID, "{}[]") {
		sourceEventID = paymentevents.EventIDFromBytes(raw)
	}
	providerTime := parseNotificationTime(n.Time)
	if providerTime.IsZero() {
		providerTime = received.UTC()
	}
	var audit json.RawMessage
	if auditID > 0 {
		audit, _ = json.Marshal(map[string]int64{"push_log_id": auditID})
	}
	return paymentevents.InboundSignal{
		Event: PaymentEvent{
			Source:            paymentevents.SourcePush,
			Provider:          providerFromNotification(n),
			SourceEventID:     sourceEventID,
			Sender:            n.senderName(),
			AmountMinor:       amountMinor,
			Currency:          strings.ToUpper(strings.TrimSpace(currency)),
			Description:       strings.TrimSpace(n.Title + " " + n.Text),
			ProviderTimestamp: providerTime,
			ReceivedTimestamp: received.UTC(),
			RawMessageHash:    paymentevents.EventIDFromBytes(raw),
			AuditMetadata:     audit,
		},
		Presentation: paymentevents.Presentation{
			App: n.App, Title: n.Title, Text: n.Text,
			Normalized: normalize(n.Title + " " + n.Text),
		},
		Validation: paymentevents.Validation{Accepted: true},
		AuditID:    auditID,
	}
}

func providerFromNotification(n Notification) string {
	if provider := paymentevents.NormalizeProvider(n.App); provider == "WISE" || provider == "PayPal" || provider == "Revolut" || provider == "N26" {
		return provider
	}
	content := strings.ToLower(n.App + " " + n.Title + " " + n.Text)
	for _, candidate := range []string{"paypal", "wise", "revolut", "n26"} {
		if strings.Contains(content, candidate) {
			return paymentevents.NormalizeProvider(candidate)
		}
	}
	return paymentevents.NormalizeProvider(n.App)
}

func parseNotificationTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC()
		}
	}
	// MacroDroid and Android notification forwarders commonly send Unix epoch
	// seconds (10 digits) or milliseconds (13 digits).
	if epoch, err := strconv.ParseInt(value, 10, 64); err == nil && epoch > 0 {
		if len(value) >= 13 {
			return time.UnixMilli(epoch).UTC()
		}
		if len(value) >= 9 {
			return time.Unix(epoch, 0).UTC()
		}
	}
	return time.Time{}
}

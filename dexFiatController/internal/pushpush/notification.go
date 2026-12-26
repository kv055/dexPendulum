package pushpush

import (
	"strings"

	"github.com/shopspring/decimal"
)

// Notification is the transport payload forwarded by a provider app through a
// push forwarder such as MacroDroid.
type Notification struct {
	App   string `json:"app"`
	Title string `json:"title"`
	Text  string `json:"text"`
	Time  string `json:"time"`
}

func (n Notification) amountAndCurrency() (float64, string) {
	amount, currency := parseAmount(n.Title + " " + n.Text)
	return amount, strings.ToUpper(strings.TrimSpace(currency))
}

// amountMinorAndCurrency converts the extracted decimal amount directly into
// exact integer minor units (cents) without passing through float64.
func (n Notification) amountMinorAndCurrency() (int64, string) {
	amount, currency := parseAmountDecimal(n.Title + " " + n.Text)
	minor := amount.Mul(decimal.NewFromInt(100)).Round(0).IntPart()
	return minor, strings.ToUpper(strings.TrimSpace(currency))
}

func (n Notification) senderName() string {
	return parseSenderName(n.Title + " " + n.Text)
}

func abs(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}

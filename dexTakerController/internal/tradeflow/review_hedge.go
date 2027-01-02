package tradeflow

import (
	"fmt"
	"strings"

	"dexTakerController/internal/cexaccount"
)

// terminalSpotFill reports whether the exchange proves how much BTC a finished
// order bought. The fill can be partial. A fill above the requested quantity
// contradicts the order, so its amount is not trusted.
func terminalSpotFill(spot *cexaccount.SpotOrderResult, requested float64) bool {
	if spot == nil || strings.TrimSpace(spot.OrderID) == "" || spot.Execution == nil || spot.Execution.PollIncomplete ||
		!positiveFinite(spot.Execution.FilledBTC) || spot.Execution.FilledBTC > requested+0.5e-8 {
		return false
	}
	switch strings.ToLower(spotFillStatus(spot)) {
	case "filled", "canceled", "cancelled", "expired":
		return true
	default:
		return false
	}
}

// checkSpotFill returns the BTC to withdraw, or why the trade cannot continue
// with a terminal fill.
func checkSpotFill(spot *cexaccount.SpotOrderResult, order Order, requested float64) (float64, error) {
	if !spotMatchesOrder(spot, requested) {
		return 0, fmt.Errorf("spot order %s bought only %.8f of %.8f BTC, not matching the requested amount", spot.OrderID, spot.Execution.FilledBTC, requested)
	}
	return spotWithdrawal(spot, order)
}

func unhedgedDetail(cause string, filled float64, venue string) string {
	return fmt.Sprintf("%s. UNHEDGED: %.8f BTC is below the minimum order on %s. Sell or hedge it manually", cause, filled, venue)
}

func reviewHedgedDetail(cause string, filled, hedged float64, venue string) string {
	detail := fmt.Sprintf("%s. Hedged %.8f BTC on %s", cause, hedged, venue)
	if rest := filled - hedged; rest >= 0.5e-8 {
		detail += fmt.Sprintf("; %.8f BTC remains unhedged", rest)
	}
	return detail + ". Nothing was withdrawn. Sell the BTC and close the short together"
}

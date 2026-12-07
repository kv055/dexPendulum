package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"commons/tradecost"
)

const (
	// oneSatBTC and oneCent are the smallest steps a venue accepts in each unit.
	oneSatBTC = 1e-8
	oneCent   = 0.01
)

// sizedAmount is a trade size in both units, priced at the offer's price.
type sizedAmount struct {
	BTC  float64
	Fiat float64
}

// checkOfferAmountLimits checks a trade size against the limits the maker
// actually set, and returns the size to quote or an operator-facing reason.
//
// The maker fixes an offer's volume in one unit, recorded in
// VolumeDenomination ("BTC" or the fiat code). Only that unit's min/max are
// binding. The other unit's limits are the snapshot's conversion at its price,
// which is rounded and goes stale as a floating price moves. Checking it would reject
// sizes the venue accepts: a Bisq offer of 0.02 BTC worth 878.46 EUR was
// stored with fiat_max 878, so its full size always failed a fiat check.
//
// A size within one step (1 sat or 1 cent) outside a binding limit is snapped
// onto it, because converting a typed amount between units can round across
// the limit. The other unit is then recomputed at price.
//
// Offers persisted before the denomination was recorded keep the old check of
// every known limit.
func checkOfferAmountLimits(o *LiveOffer, amt sizedAmount, price float64) (sizedAmount, string) {
	denomination := strings.TrimSpace(o.VolumeDenomination)
	checkBTC := denomination == "" || strings.EqualFold(denomination, "BTC")
	checkFiat := denomination == "" || !strings.EqualFold(denomination, "BTC")

	if checkBTC {
		snapped := false
		if o.BTCMin != nil && amt.BTC < *o.BTCMin && *o.BTCMin-amt.BTC < oneSatBTC+1e-12 {
			amt.BTC, snapped = *o.BTCMin, true
		}
		if o.BTCMax != nil && amt.BTC > *o.BTCMax && amt.BTC-*o.BTCMax < oneSatBTC+1e-12 {
			amt.BTC, snapped = *o.BTCMax, true
		}
		if snapped && denomination != "" && price > 0 {
			amt.Fiat = tradecost.Round2(amt.BTC * price)
		}
		if o.BTCMin != nil && amt.BTC+1e-12 < *o.BTCMin {
			return amt, fmt.Sprintf("%s BTC is below this offer's minimum of %s BTC. Enter a larger amount.", formatBTCAmount(amt.BTC), formatBTCAmount(*o.BTCMin))
		}
		if o.BTCMax != nil && amt.BTC-1e-12 > *o.BTCMax {
			return amt, fmt.Sprintf("%s BTC is above this offer's maximum of %s BTC. Enter a smaller amount.", formatBTCAmount(amt.BTC), formatBTCAmount(*o.BTCMax))
		}
	}
	if checkFiat {
		snapped := false
		if o.FiatMin != nil {
			if lo := *o.FiatMin; amt.Fiat < lo && lo-amt.Fiat < oneCent+1e-9 {
				amt.Fiat, snapped = lo, true
			}
		}
		if o.FiatMax != nil {
			if hi := *o.FiatMax; amt.Fiat > hi && amt.Fiat-hi < oneCent+1e-9 {
				amt.Fiat, snapped = hi, true
			}
		}
		if snapped && denomination != "" && price > 0 {
			amt.BTC = tradecost.Round8(amt.Fiat / price)
		}
		if o.FiatMin != nil && amt.Fiat+0.005 < *o.FiatMin {
			return amt, fmt.Sprintf("%.2f %s is below this offer's minimum of %s %s. Enter a larger amount.", amt.Fiat, o.FiatCurrency, formatFiatLimit(*o.FiatMin), o.FiatCurrency)
		}
		if o.FiatMax != nil && amt.Fiat-0.005 > *o.FiatMax {
			return amt, fmt.Sprintf("%.2f %s is above this offer's maximum of %s %s. Enter a smaller amount.", amt.Fiat, o.FiatCurrency, formatFiatLimit(*o.FiatMax), o.FiatCurrency)
		}
	}
	return amt, ""
}

// formatFiatLimit prints a fiat limit without trailing zero cents: "878",
// "47729.94".
func formatFiatLimit(v float64) string {
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}

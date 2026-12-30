// Package offerprice distinguishes legacy placeholder quotes from priced listings.
package offerprice

import "strings"

// PeachBidPrefix separates v069 bids from legacy bids and asks. The offers
// unique key includes exchange and fiat but does not include direction.
const PeachBidPrefix = "bid:"

func IsPlaceholder(exchange, direction, id string) bool {
	return strings.EqualFold(exchange, "peachbitcoin") && strings.EqualFold(direction, "bid") && !strings.HasPrefix(id, PeachBidPrefix)
}

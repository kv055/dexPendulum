package telegram

import "strings"

// UpdateOwner names the service that handles a Telegram update. Both services
// share one bot, and Telegram delivers every update to a single consumer (a
// webhook or one getUpdates poller), so the consumer routes by owner.
type UpdateOwner string

const (
	// OwnerTaker is dexTakerController: trade-chat relay replies, relay
	// callbacks ("reply:<exchange>:<orderID>"), and bot pairing.
	OwnerTaker UpdateOwner = "taker"
	// OwnerFiat is dexFiatController pushpush: payment escalation buttons.
	OwnerFiat UpdateOwner = "fiat"
)

// fiatCallbackPrefixes are the callback_data prefixes dexFiatController emits
// (internal/pushpush/telegram.go):
//
//	yes:<id> / no:<id>        classify a notification
//	pick:<id>:<txID>          choose the matching transaction
//	pay:yes:<id> / pay:no:<id> confirm a matched payment
//
// dexTakerController's only callback prefix is "reply:". The sets are disjoint,
// so buttons already in the chat keep working without a new prefix.
var fiatCallbackPrefixes = []string{"yes", "no", "pick", "pay"}

// OwnerOf returns the service that must handle u. Callback queries are routed
// by their callback_data prefix; messages always belong to the taker.
func OwnerOf(u Update) UpdateOwner {
	if u.CallbackQuery == nil {
		return OwnerTaker
	}
	prefix, _, _ := strings.Cut(u.CallbackQuery.Data, ":")
	for _, p := range fiatCallbackPrefixes {
		if prefix == p {
			return OwnerFiat
		}
	}
	return OwnerTaker
}

package bisq

import (
	"testing"

	"commons/bisqpb"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// TestTradeInfoDisputeFieldsDecodeFromWire pins the field numbers: 17 and 29 are
// upstream TradeInfo fields, 34 is added by bisq-patches/trade-dispute-state.patch.
func TestTradeInfoDisputeFieldsDecodeFromWire(t *testing.T) {
	var raw []byte
	appendString := func(num protowire.Number, v string) {
		raw = protowire.AppendTag(raw, num, protowire.BytesType)
		raw = protowire.AppendString(raw, v)
	}
	appendString(2, "trade-1")
	appendString(17, "TRADE_PERIOD_OVER")
	appendString(29, "Pending")
	appendString(34, "MEDIATION_REQUESTED")

	msg := &bisqpb.TradeInfo{}
	if err := proto.Unmarshal(raw, msg); err != nil {
		t.Fatal(err)
	}
	trade := tradeFromProto(msg)
	if trade.TradeID != "trade-1" || trade.TradePeriodState != "TRADE_PERIOD_OVER" ||
		trade.ClosingStatus != "Pending" || trade.DisputeState != "MEDIATION_REQUESTED" {
		t.Fatalf("decoded trade = %+v", trade)
	}
	if !trade.InDispute() || !trade.TradePeriodOver() {
		t.Fatal("dispute helpers did not report the decoded state")
	}
}

func TestTradeInDispute(t *testing.T) {
	for state, want := range map[string]bool{
		"":                          false,
		"NO_DISPUTE":                false,
		"MEDIATION_REQUESTED":       true,
		"MEDIATION_STARTED_BY_PEER": true,
		"MEDIATION_CLOSED":          true,
		"DISPUTE_REQUESTED":         true,
		"REFUND_REQUEST_CLOSED":     true,
	} {
		if got := (&Trade{DisputeState: state}).InDispute(); got != want {
			t.Errorf("InDispute(%q) = %v, want %v", state, got, want)
		}
	}
	var nilTrade *Trade
	if nilTrade.InDispute() || nilTrade.TradePeriodOver() {
		t.Fatal("nil trade reported a dispute")
	}
}

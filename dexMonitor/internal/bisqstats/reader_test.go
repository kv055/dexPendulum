package bisqstats

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"commons/bisqpb"

	"google.golang.org/protobuf/proto"
)

func TestReadClosedTradeRecords(t *testing.T) {
	const taken, confirmed = 1_767_225_600_000, 1_767_229_200_000
	eur := &bisqpb.OfferPayload{CounterCurrencyCode: "eur", PaymentMethodId: "SEPA"}
	envelope := &bisqpb.PersistableEnvelope{Message: &bisqpb.PersistableEnvelope_TradableList{TradableList: &bisqpb.TradableList{Tradable: []*bisqpb.Tradable{
		{Message: &bisqpb.Tradable_BuyerAsMakerTrade{BuyerAsMakerTrade: &bisqpb.BuyerAsMakerTrade{Trade: &bisqpb.Trade{
			Uid: "contract", TakeOfferDate: taken, SellerConfirmedPaymentReceiptDate: confirmed,
			Contract: &bisqpb.Contract{OfferPayload: eur, TakerPaymentMethodId: "SEPA_INSTANT"},
		}}}},
		{Message: &bisqpb.Tradable_SellerAsTakerTrade{SellerAsTakerTrade: &bisqpb.SellerAsTakerTrade{Trade: &bisqpb.Trade{
			TakerFeeTxId: "offer-only", TakeOfferDate: taken, SellerConfirmedPaymentReceiptDate: confirmed,
			Offer: &bisqpb.Offer{Message: &bisqpb.Offer_OfferPayload{OfferPayload: eur}},
		}}}},
		{Message: &bisqpb.Tradable_SellerAsMakerTrade{SellerAsMakerTrade: &bisqpb.SellerAsMakerTrade{}}},
		{Message: &bisqpb.Tradable_BuyerAsTakerTrade{BuyerAsTakerTrade: &bisqpb.BuyerAsTakerTrade{Trade: &bisqpb.Trade{TakeOfferDate: taken}}}},
		{Message: &bisqpb.Tradable_BsqSwapSellerAsTakerTrade{BsqSwapSellerAsTakerTrade: &bisqpb.BsqSwapSellerAsTakerTrade{}}},
		{},
	}}}}
	payload, err := proto.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}

	record := func(id, role, method string) TradeRecord {
		return TradeRecord{
			TradeID: id, Role: role, PaymentMethodID: method, FiatCurrency: "EUR",
			TakeOfferAt: time.UnixMilli(taken).UTC(), SellerConfirmedAt: time.UnixMilli(confirmed).UTC(), SettlementDuration: time.Hour,
		}
	}
	wantRecords := []TradeRecord{record("contract", "buyer_as_maker", "SEPA_INSTANT"), record("offer-only", "seller_as_taker", "SEPA")}
	wantSkipped := map[string]int{
		"missing_trade_payload": 1, "missing_seller_confirmed_payment_receipt_date": 1, "bsq_swap_trade": 1, "unknown_tradable_type": 1,
	}
	for name, file := range map[string][]byte{
		"plain":               payload,
		"format version byte": append([]byte{1}, payload...),
	} {
		t.Run(name, func(t *testing.T) {
			reader := NewReader(t.TempDir())
			if err := os.WriteFile(filepath.Join(reader.dbDir, ClosedTradesFile), file, 0o600); err != nil {
				t.Fatal(err)
			}
			records, skipped, err := reader.ReadClosedTradeRecords()
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 2 || records[0] != wantRecords[0] || records[1] != wantRecords[1] {
				t.Errorf("records = %+v, want %+v", records, wantRecords)
			}
			if !maps.Equal(skipped, wantSkipped) {
				t.Errorf("skipped = %v, want %v", skipped, wantSkipped)
			}
		})
	}
}

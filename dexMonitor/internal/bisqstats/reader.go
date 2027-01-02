package bisqstats

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"commons/bisqpb"

	"google.golang.org/protobuf/proto"
)

// ClosedTradesFile is the Bisq database file that stores closed trades.
const ClosedTradesFile = "ClosedTrades"

// Reader decodes Bisq's local ClosedTrades persistence file into internal trade
// records.
type Reader struct {
	dbDir string
}

// NewReader creates a Bisq stats reader rooted at dbDir.
func NewReader(dbDir string) *Reader {
	return &Reader{dbDir: dbDir}
}

// DefaultDBDir returns the default Bisq database directory below appDataDir.
func DefaultDBDir(appDataDir string) string {
	if appDataDir == "" {
		appDataDir = "/home/appuser/.local/share/Bisq"
	}
	return filepath.Join(appDataDir, "btc_mainnet", "db")
}

// ClosedTradesPath returns the full path to the Bisq ClosedTrades file.
func (r *Reader) ClosedTradesPath() string {
	return filepath.Join(r.dbDir, ClosedTradesFile)
}

// ReadClosedTradeRecords reads closed Bisq trades and reports skipped record counts by reason.
func (r *Reader) ReadClosedTradeRecords() ([]TradeRecord, map[string]int, error) {
	payload, err := os.ReadFile(r.ClosedTradesPath())
	if err != nil {
		return nil, nil, fmt.Errorf("read closed trades: %w", err)
	}

	envelope := &bisqpb.PersistableEnvelope{}
	if err := proto.Unmarshal(payload, envelope); err != nil {
		// Bisq prefixes some persisted files with a single format/version byte.
		// Retrying from byte 1 keeps the parser resilient to that local encoding.
		if len(payload) < 2 || proto.Unmarshal(payload[1:], envelope) != nil {
			return nil, nil, fmt.Errorf("decode closed trades protobuf: %w", err)
		}
	}

	tradables := envelope.GetTradableList().GetTradable()
	records := make([]TradeRecord, 0, len(tradables))
	skipped := map[string]int{}

	for _, tradable := range tradables {
		record, reason, ok := parseTradable(tradable)
		if !ok {
			skipped[reason]++
			continue
		}
		records = append(records, record)
	}

	return records, skipped, nil
}

func parseTradable(tradable *bisqpb.Tradable) (TradeRecord, string, bool) {
	switch t := tradable.GetMessage().(type) {
	case *bisqpb.Tradable_BuyerAsMakerTrade:
		return parseTrade(t.BuyerAsMakerTrade.GetTrade(), "buyer_as_maker")
	case *bisqpb.Tradable_BuyerAsTakerTrade:
		return parseTrade(t.BuyerAsTakerTrade.GetTrade(), "buyer_as_taker")
	case *bisqpb.Tradable_SellerAsMakerTrade:
		return parseTrade(t.SellerAsMakerTrade.GetTrade(), "seller_as_maker")
	case *bisqpb.Tradable_SellerAsTakerTrade:
		return parseTrade(t.SellerAsTakerTrade.GetTrade(), "seller_as_taker")
	case *bisqpb.Tradable_BsqSwapBuyerAsMakerTrade,
		*bisqpb.Tradable_BsqSwapBuyerAsTakerTrade,
		*bisqpb.Tradable_BsqSwapSellerAsMakerTrade,
		*bisqpb.Tradable_BsqSwapSellerAsTakerTrade:
		return TradeRecord{}, "bsq_swap_trade", false
	default:
		return TradeRecord{}, "unknown_tradable_type", false
	}
}

func parseTrade(trade *bisqpb.Trade, role string) (TradeRecord, string, bool) {
	if trade == nil {
		return TradeRecord{}, "missing_trade_payload", false
	}

	takeOfferAt := unixMillis(trade.GetTakeOfferDate())
	if takeOfferAt.IsZero() {
		return TradeRecord{}, "missing_take_offer_date", false
	}

	sellerConfirmedAt := unixMillis(trade.GetSellerConfirmedPaymentReceiptDate())
	if sellerConfirmedAt.IsZero() {
		return TradeRecord{}, "missing_seller_confirmed_payment_receipt_date", false
	}
	if sellerConfirmedAt.Before(takeOfferAt) {
		return TradeRecord{}, "negative_duration", false
	}

	paymentMethodID, fiatCurrency := tradeMarketInfo(trade)
	if fiatCurrency == "" || strings.EqualFold(fiatCurrency, "BTC") || strings.EqualFold(fiatCurrency, "BSQ") {
		return TradeRecord{}, "non_fiat_trade", false
	}

	return TradeRecord{
		TradeID:            cmp.Or(trade.GetUid(), trade.GetTakerFeeTxId()),
		Role:               role,
		PaymentMethodID:    paymentMethodID,
		FiatCurrency:       strings.ToUpper(fiatCurrency),
		TakeOfferAt:        takeOfferAt,
		SellerConfirmedAt:  sellerConfirmedAt,
		SettlementDuration: sellerConfirmedAt.Sub(takeOfferAt),
	}, "", true
}

// tradeMarketInfo prefers the contract and falls back to the offer, which is only
// consulted when the contract names no currency.
func tradeMarketInfo(trade *bisqpb.Trade) (paymentMethodID string, fiatCurrency string) {
	contract := trade.GetContract()
	paymentMethodID = cmp.Or(
		contract.GetTakerPaymentMethodId(),
		contract.GetMakerPaymentMethodId(),
		contract.GetOfferPayload().GetPaymentMethodId(),
	)
	fiatCurrency = contract.GetOfferPayload().GetCounterCurrencyCode()
	if fiatCurrency == "" {
		offer := trade.GetOffer().GetOfferPayload()
		paymentMethodID = cmp.Or(paymentMethodID, offer.GetPaymentMethodId())
		fiatCurrency = offer.GetCounterCurrencyCode()
	}
	return strings.TrimSpace(paymentMethodID), strings.TrimSpace(fiatCurrency)
}

func unixMillis(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

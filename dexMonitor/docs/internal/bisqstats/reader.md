# `internal/bisqstats/reader.go`

Source package: `bisqstats`  
Source lines: `152`

## Package Purpose

This file contributes to the `bisqstats` package.

## File Role

This file defines 1 type(s), implements 8 function or method entry point(s), declares 1 package value(s).

## Runtime Behavior

- Decodes Bisq's persisted protobuf file with the `commons/bisqpb` stubs.
- Uses time windows, timestamps, or duration calculations.

## Types

### `Reader`

Reader decodes Bisq's local ClosedTrades persistence file into internal trade
records.

Fields:

- `dbDir` `string`: Stores the db dir value for the reader.

## Functions and Methods

### `NewReader`

NewReader creates a Bisq stats reader rooted at dbDir.

Signature: `func NewReader(dbDir string) *Reader`

### `DefaultDBDir`

DefaultDBDir returns the default Bisq database directory below appDataDir.

Signature: `func DefaultDBDir(appDataDir string) string`

### `(*Reader).ClosedTradesPath`

ClosedTradesPath returns the full path to the Bisq ClosedTrades file.

Signature: `func (r *Reader) ClosedTradesPath() string`

### `(*Reader).ReadClosedTradeRecords`

ReadClosedTradeRecords reads closed Bisq trades and reports skipped record counts by reason.

Signature: `func (r *Reader) ReadClosedTradeRecords() ([]TradeRecord, map[string]int, error)`

### `parseTradable`

This function is part of the `bisqstats` package implementation.

Signature: `func parseTradable(tradable *bisqpb.Tradable) (TradeRecord, string, bool)`

### `parseTrade`

This function is part of the `bisqstats` package implementation.

Signature: `func parseTrade(trade *bisqpb.Trade, role string) (TradeRecord, string, bool)`

### `tradeMarketInfo`

tradeMarketInfo prefers the contract and falls back to the offer, which is only
consulted when the contract names no currency.

Signature: `func tradeMarketInfo(trade *bisqpb.Trade) (paymentMethodID string, fiatCurrency string)`

### `unixMillis`

This function is part of the `bisqstats` package implementation.

Signature: `func unixMillis(ms int64) time.Time`

## Constants and Variables

- `ClosedTradesFile`: ClosedTradesFile is the Bisq database file that stores closed trades.

## Key Dependencies

- `cmp`
- `fmt`
- `os`
- `path/filepath`
- `strings`
- `time`
- `commons/bisqpb`
- `google.golang.org/protobuf/proto`

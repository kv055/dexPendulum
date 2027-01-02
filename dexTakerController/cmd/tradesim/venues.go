//go:build tradesim

package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"commons/tradesim"
	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/cex"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/pretrade"
	lnd "dexTakerController/internal/wallethub"
)

const (
	poolAddress    = "sim:pool"
	escrowAddress  = "sim:escrow"
	initialPool    = 5_000_000
	initialReserve = 100_000
	initialCash    = 200_000
	initialMargin  = 30_000
	grossSat       = tradesim.PrincipalSat + tradesim.WithdrawalSat
	paymentCents   = tradesim.PrincipalSat * tradesim.OfferEUR / 1e6
	dexFeeSat      = tradesim.PrincipalSat * tradesim.DexBPS / 10_000
	closePriceEUR  = 50400
	partialSat     = 500_000
	hedgeVenue     = "coinbase_futures"
)

func sats(btc float64) int64     { return int64(math.Round(btc * 1e8)) }
func euros(cents int64) float64  { return float64(cents) / 100 }
func btc(sat int64) float64      { return float64(sat) / 1e8 }
func valueCents(sat int64) int64 { return sat * tradesim.PriceEUR / 1_000_000 }

// Only these balances belong to the trader. The fee accounts and buyer below
// are counterparties, so a transfer into them reduces the trader's wealth.
type balances struct {
	CashCents, BankCents, MarginCents, LockedCents                                int64
	SpotSat, PendingSat, PoolSat, ReserveSat, EscrowSat, DepositSat, ReturningSat int64
	ShortSat                                                                      int64
}
type receipts struct {
	PurchasedSat, FilledCents, SpotFeeCents, WithdrawalSat   int64
	OpenFeeCents, CloseFeeCents, FundingCents, HedgePnLCents int64
	MinerSat, DexSat, BuyerSat, PostedSat, RefundedSat       int64
}

type venue struct {
	fault                                    string
	Calls                                    struct{ Buy, Open, Withdraw, Take, Fund, Release, Close, Refund, Lookup int }
	Balances                                 balances
	Receipts                                 receipts
	Events                                   []string
	scenario, offer, contract, withdrawalKey string
	requestID                                uint64
	confirmed, proved, released, replenished bool
	cancelled, refunded                      bool
	open, close                              *cexaccount.HedgeOrderStatus
	checker                                  *cexaccount.Service
}

func newVenue(scenario, offer string) *venue {
	v := &venue{scenario: scenario, offer: offer, Balances: balances{CashCents: initialCash, MarginCents: initialMargin, PoolSat: initialPool, ReserveSat: initialReserve}}
	v.checker = cexaccount.NewService(nil, cexaccount.Config{}).WithPreTradeChecker(v.bidChecker())
	return v
}

func (v *venue) event(s string, args ...any) { v.Events = append(v.Events, fmt.Sprintf(s, args...)) }
func (v *venue) full() bool                  { return v.scenario == pretrade.TradeModeHedgefullSingleCollateral }
func (v *venue) replacedFee() int64 {
	if v.full() {
		return 0
	}
	return tradesim.NetworkSat
}
func (v *venue) gross() int64 { return grossSat + v.replacedFee() }
func (v *venue) net() int64   { return tradesim.PrincipalSat + v.replacedFee() }
func (v *venue) deposit() int64 {
	if v.scenario == tradesim.DepositScenario {
		return tradesim.DepositSat
	}
	return 0
}

func (v *venue) txid(n int) string { return fmt.Sprintf("%062x%02x", v.offer, n) }
func (v *venue) PreTradeCheck(ctx context.Context, p pretrade.Params) (*pretrade.Report, error) {
	return v.checker.PreTradeCheck(ctx, p)
}

func (v *venue) CheckSpotSize(amount float64) error {
	if sats(amount) != v.gross() {
		return fmt.Errorf("expected gross purchase of %d sat, got %.8f BTC", v.gross(), amount)
	}
	return nil
}

func (v *venue) CheckBinanceWithdrawal(context.Context, float64, float64, float64) error {
	return errors.New("Binance withdrawals are not simulated")
}

func (v *venue) MarketBuyBTCForRefill(ctx context.Context, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	if v.full() || v.Balances.EscrowSat != tradesim.PrincipalSat {
		return nil, errors.New("refill without funded escrow")
	}
	return v.buy(amount, p)
}

func (v *venue) MarketBuyBTC(ctx context.Context, amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	if !v.full() {
		return nil, errors.New("unexpected buy before funding")
	}
	return v.buy(amount, p)
}

func (v *venue) buy(amount float64, p pretrade.Params) (*cexaccount.SpotOrderResult, error) {
	v.Calls.Buy++
	if err := v.CheckSpotSize(amount); err != nil {
		return nil, err
	}
	if (v.fault == "spot-no-fill" || v.fault == "refill-no-fill") && v.Calls.Buy == 1 {
		v.event("Kraken closed the price-limited order without a fill")
		return &cexaccount.SpotOrderResult{
			Provider: p.Provider, Pair: "BTCEUR", Side: "buy", RequestedBTC: amount, OrderID: v.offer + "-empty",
			Status: "canceled", SubmittedAt: time.Now().UTC().Format(time.RFC3339Nano),
			Execution: &cexaccount.ExecutionDetail{OrderStatus: "canceled"},
		}, nil
	}
	requested := amount
	status := "filled"
	if v.fault == "partial-fill" {
		amount = btc(partialSat)
		status = "canceled" // The rest of the order was closed unfilled.
	}
	fill := valueCents(sats(amount))
	fee := (fill*tradesim.SpotBPS + 5000) / 10000
	if !strings.EqualFold(p.Provider, "kraken") || p.FiatCurrency != "EUR" || v.Receipts.PurchasedSat != 0 ||
		v.Balances.CashCents < fill+fee {
		return nil, errors.New("invalid or duplicate spot buy")
	}
	v.Balances.CashCents -= fill + fee
	v.Balances.SpotSat += sats(amount)
	v.Receipts.PurchasedSat = sats(amount)
	v.Receipts.FilledCents = fill
	v.Receipts.SpotFeeCents = fee
	v.event("Kraken filled %d sat for €%.2f plus €%.2f", sats(amount), euros(fill), euros(fee))
	if v.fault == "crash-after-fill" {
		v.crash()
	}
	if v.fault == "spot-timeout" {
		return nil, context.DeadlineExceeded
	}
	return &cexaccount.SpotOrderResult{
		Provider: p.Provider, Pair: "BTCEUR", Side: "buy", RequestedBTC: requested, OrderID: v.offer + "-buy",
		Status: status, SubmittedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Execution: &cexaccount.ExecutionDetail{
			FilledBTC: amount, AverageRate: tradesim.PriceEUR, FilledFiat: euros(fill), OrderStatus: status,
			Fees: []cexaccount.FeeLine{{Asset: "EUR", Amount: euros(fee)}},
		},
	}, nil
}

func (v *venue) PrepareHedge(ctx context.Context, p pretrade.Params) error {
	return v.CheckHedgeInstrument(ctx, p.HedgeVenue, p.HedgeNotionalBTC)
}

func (v *venue) CheckHedgeInstrument(_ context.Context, venue string, amount float64) error {
	want := int64(tradesim.PrincipalSat)
	if v.fault == "partial-fill" && v.Receipts.PurchasedSat != 0 {
		want = partialSat
	}
	if !v.full() || venue != hedgeVenue || sats(amount) != want {
		return errors.New("unexpected hedge instrument or notional")
	}
	return nil
}

func (v *venue) OpenHedge(ctx context.Context, venue, side string, amount, leverage float64, key string) (*cexaccount.HedgeOpenResult, error) {
	v.Calls.Open++
	if v.fault == "hedge-failed" {
		return nil, fmt.Errorf("%w: simulated hedge-failed", cex.ErrRefused)
	}
	if err := v.CheckHedgeInstrument(ctx, venue, amount); err != nil {
		return nil, err
	}
	first := v.open == nil && v.Balances.SpotSat == v.Receipts.PurchasedSat
	if side != "short" || leverage != 5 || key == "" || v.Balances.ShortSat != 0 || !(first || v.refunded) {
		return nil, errors.New("invalid hedge open")
	}
	v.open = &cexaccount.HedgeOrderStatus{
		Venue: venue, Instrument: "BTC-PERP", Side: side, OrderID: fmt.Sprintf("%s-open%d", v.offer, v.Calls.Open), ClientOrderID: key,
		Status: "filled", FilledBTC: amount,
	}
	v.Balances.ShortSat = sats(amount)
	v.Balances.LockedCents = 10_000
	v.Receipts.OpenFeeCents += 40
	v.Balances.MarginCents -= v.Balances.LockedCents + 40
	v.event("Coinbase Futures opened a %d sat short and locked €100 margin", sats(amount))
	if v.fault == "hedge-timeout" {
		return nil, context.DeadlineExceeded
	}
	return &cexaccount.HedgeOpenResult{
		Venue: venue, Instrument: v.open.Instrument, Side: side, BTCNotional: amount,
		OrderID: v.open.OrderID, ClientOrderID: key, Status: "filled",
		SubmittedAt: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (v *venue) CloseHedge(ctx context.Context, venue, side string, amount float64, key string) (*cexaccount.HedgeCloseResult, error) {
	v.Calls.Close++
	if err := v.CheckHedgeInstrument(ctx, venue, amount); err != nil {
		return nil, err
	}
	if v.contract == "" || v.Balances.EscrowSat != tradesim.PrincipalSat || v.released {
		return nil, errors.New("expected hedge close on a funded offer before escrow release")
	}
	if side != "long" || key == "" || v.close != nil || sats(amount) != v.Balances.ShortSat {
		return nil, errors.New("invalid or duplicate hedge close")
	}
	if v.fault == "close-failed" {
		return nil, errors.New("simulated close-failed")
	}
	v.close = &cexaccount.HedgeOrderStatus{
		Venue: venue, Instrument: "BTC-PERP", Side: side, OrderID: v.offer + "-close", ClientOrderID: key,
		Status: "filled", FilledBTC: amount,
	}
	v.Receipts.CloseFeeCents = 50
	v.Receipts.FundingCents = 10
	v.Receipts.HedgePnLCents = (tradesim.PriceEUR - closePriceEUR) * v.Balances.ShortSat / 1_000_000
	v.Balances.MarginCents += v.Balances.LockedCents + v.Receipts.HedgePnLCents - v.Receipts.CloseFeeCents - v.Receipts.FundingCents
	v.Balances.LockedCents = 0
	v.Balances.ShortSat -= sats(amount)
	v.event("Reduce-only close at €%d returned margin and realized €%.2f before fees", closePriceEUR, euros(v.Receipts.HedgePnLCents))
	if v.fault == "close-timeout" {
		return nil, context.DeadlineExceeded
	}
	return &cexaccount.HedgeCloseResult{
		Venue: venue, Instrument: v.close.Instrument, Side: side, BTCNotional: amount,
		OrderID: v.close.OrderID, ClientOrderID: key, Status: "filled",
		SubmittedAt: time.Now().UTC().Format(time.RFC3339), ReduceOnly: true,
	}, nil
}

func (v *venue) QueryHedgeOrder(_ context.Context, venue, id, key string) (*cexaccount.HedgeOrderStatus, error) {
	for _, o := range []*cexaccount.HedgeOrderStatus{v.open, v.close} {
		if o != nil && o.Venue == venue && (id != "" || key != "") && (id == "" || id == o.OrderID) && (key == "" ||
			key == o.ClientOrderID) {
			copy := *o
			return &copy, nil
		}
	}
	return nil, errors.New("unknown hedge order")
}

func (v *venue) LiveHedgePosition(_ context.Context, venue string) (*cexaccount.HedgeSnapshot, error) {
	if venue != hedgeVenue {
		return nil, errors.New("unknown venue")
	}
	side := "flat"
	if v.Balances.ShortSat > 0 {
		side = "short"
	}
	return &cexaccount.HedgeSnapshot{Venue: venue, Side: side, SizeBTC: btc(v.Balances.ShortSat)}, nil
}

func (v *venue) WithdrawSpotToLND(_ context.Context, provider string, amount float64, address, key string) (*lnd.WithdrawFromExchangeResult, error) {
	v.Calls.Withdraw++
	if !strings.EqualFold(provider, "kraken") || address != poolAddress || key == "" || v.withdrawalKey != "" ||
		sats(amount) != v.gross() || v.Balances.SpotSat != sats(amount) ||
		v.full() && v.Balances.ShortSat != tradesim.PrincipalSat {
		return nil, errors.New("invalid withdrawal or missing hedge")
	}
	v.withdrawalKey = key
	v.Balances.SpotSat -= sats(amount)
	v.Receipts.WithdrawalSat = tradesim.WithdrawalSat
	v.Balances.PendingSat = sats(amount) - v.Receipts.WithdrawalSat
	v.event("Withdrawal sent to the pool · %d sat pending confirmation", v.Balances.PendingSat)
	if v.fault == "withdraw-timeout" || v.fault == "withdraw-unknown" {
		return nil, context.DeadlineExceeded
	}
	return &lnd.WithdrawFromExchangeResult{
		Exchange: provider, WithdrawalID: v.offer + "-withdraw", WalletAddress: address, ClientRequestID: key,
	}, nil
}

func (v *venue) GetWithdrawalStatus(_ context.Context, provider, id, key string) (*cexaccount.WithdrawalStatus, error) {
	if !strings.EqualFold(provider, "kraken") || id != v.offer+"-withdraw" || v.withdrawalKey == "" ||
		key != "" && key != v.withdrawalKey {
		return nil, errors.New("withdrawal identity mismatch")
	}
	return &cexaccount.WithdrawalStatus{Provider: provider, WithdrawalID: id, CexStatus: "completed", TxHash: v.txid(1), Address: poolAddress, AmountBTC: fmt.Sprintf("%.8f", btc(v.Receipts.PurchasedSat)), FeeBTC: btc(v.Receipts.WithdrawalSat)}, nil
}

func (v *venue) WithdrawalAlreadySent(ctx context.Context, provider, key string, amount float64, address string, within time.Duration) (*cexaccount.WithdrawalStatus, error) {
	if v.fault == "withdraw-unknown" {
		return nil, nil
	}
	if v.withdrawalKey == "" {
		return nil, nil
	}
	if address != poolAddress || sats(amount) != v.gross() || key != v.withdrawalKey {
		return nil, errors.New("withdrawal mismatch")
	}
	return v.GetWithdrawalStatus(ctx, provider, v.offer+"-withdraw", key)
}

func (v *venue) ProveFunding(_ context.Context, hash, address string, min uint64, depth int64) (*bitcoin.FundingProof, error) {
	if hash == v.txid(4) && address == poolAddress && min == uint64(v.deposit()) && min > 0 {
		if v.Receipts.RefundedSat != v.deposit() || depth > 1 {
			return nil, bitcoin.ErrFundingUnconfirmed
		}
		return &bitcoin.FundingProof{TxID: hash, Address: address, AmountSats: min, Confirmations: 1}, nil
	}
	if hash != v.txid(1) || address != poolAddress || min != uint64(v.net()) {
		return nil, errors.New("unexpected withdrawal proof")
	}
	if !v.confirmed || depth > 1 {
		return nil, bitcoin.ErrFundingUnconfirmed
	}
	v.proved = true
	return &bitcoin.FundingProof{TxID: hash, Address: address, AmountSats: uint64(v.net()), Confirmations: 1}, nil
}

func (v *venue) confirm() error {
	if v.confirmed || v.Balances.PendingSat != v.net() {
		return errors.New("no matching unconfirmed output")
	}
	v.confirmed = true
	v.Balances.PoolSat += v.Balances.PendingSat
	v.Balances.PendingSat = 0
	v.event("One Bitcoin confirmation credited %d sat to the pool", v.net())
	return nil
}

func (v *venue) LNDPoolBalanceBTC(context.Context, string) (float64, error) {
	return btc(v.Balances.PoolSat), nil
}

func (v *venue) Take(_ context.Context, in dexaccount.OfferInput) (*dexaccount.TakeResult, error) {
	v.Calls.Take++
	if v.fault == "offer-gone" {
		return nil, errors.New("simulated offer-gone")
	}
	if v.contract != "" || in.RequestID == 0 || in.Exchange != "hodlhodl" || in.OfferID != v.offer ||
		sats(in.BTCAmount) != tradesim.PrincipalSat || in.FiatAmount != paymentCents/100 || in.FiatCurrency != "EUR" ||
		in.PaymentMethod != "SEPA" || v.full() && !v.proved {
		return nil, fmt.Errorf("offer terms or funding mismatch for %s", in.OfferID)
	}
	v.requestID = in.RequestID
	v.contract = fmt.Sprintf("sim-contract-%d", in.RequestID)
	v.event("Accepted HodlHodl offer · %s", v.contract)
	return &dexaccount.TakeResult{DepositAddress: escrowAddress, Execution: map[string]any{"exchange": in.Exchange, "contract_id": v.contract, "volume_sat": tradesim.PrincipalSat, "security_deposit_sat": v.deposit(), "offer_id": in.OfferID, "fiat_amount": in.FiatAmount}}, nil
}

func (v *venue) ResolveDeposit(_ context.Context, exchange string, execution map[string]any) (string, string, error) {
	if exchange != "hodlhodl" || v.contract == "" || execution["contract_id"] != v.contract {
		return "", "", errors.New("unknown contract")
	}
	return escrowAddress, "", nil
}

func (v *venue) SendOnChainWithLabel(ctx context.Context, address string, amount, rate int64, label string) (string, error) {
	if label == "" {
		return "", errors.New("missing relay intent label")
	}
	return v.SendOnChain(ctx, address, amount, rate)
}

func (v *venue) SendOnChain(_ context.Context, address string, amount, rate int64) (string, error) {
	v.Calls.Fund++
	debit := amount + tradesim.NetworkSat
	if address != escrowAddress || v.contract == "" || amount != tradesim.PrincipalSat+v.deposit() || rate <= 0 ||
		v.Balances.PoolSat < debit || v.Balances.EscrowSat != 0 || v.released {
		return "", fmt.Errorf("invalid escrow funding of %d sat", amount)
	}
	v.Balances.PoolSat -= debit
	v.Receipts.MinerSat += tradesim.NetworkSat
	v.Balances.EscrowSat = amount - v.deposit()
	v.Balances.DepositSat = v.deposit()
	v.Receipts.PostedSat = v.deposit()
	v.event("Funded escrow with %d sat · %d sat mining fee", amount, tradesim.NetworkSat)
	return v.txid(2), nil
}

func (v *venue) PayInvoice(context.Context, string, int64) (string, error) {
	return "", errors.New("this fixture only supports on-chain payments")
}

// A hedgeless refill now covers the exact wallet fee. Only the hedged
// fixture needs an explicit reserve transfer.
func (v *venue) restoreFee() error {
	if !v.full() {
		if !v.confirmed || v.Balances.PoolSat+v.Balances.DepositSat != initialPool {
			return errors.New("replacement did not cover the wallet debit")
		}
		v.event("Replacement purchase covered the %d sat wallet fee", tradesim.NetworkSat)
		return nil
	}
	if v.replenished || !v.confirmed || v.Balances.PoolSat+v.Balances.DepositSat+tradesim.NetworkSat != initialPool ||
		v.Balances.ReserveSat < tradesim.NetworkSat {
		return errors.New("pool difference does not equal the funding fee")
	}
	v.Balances.ReserveSat -= tradesim.NetworkSat
	v.Balances.PoolSat += tradesim.NetworkSat
	v.replenished = true
	v.event("Transferred %d sat from the simulation fee reserve to the pool", tradesim.NetworkSat)
	return nil
}

func (v *venue) receive() error {
	if v.Balances.EscrowSat != tradesim.PrincipalSat || v.Balances.BankCents != 0 {
		return errors.New("no unpaid escrow")
	}
	v.Balances.BankCents += paymentCents
	v.event("Simulated bank credited €%.2f via SEPA · operator confirmation pending", euros(paymentCents))
	return nil
}

func (v *venue) Release(_ context.Context, in dexaccount.ReleaseInput) (*dexaccount.ReleaseResult, error) {
	v.Calls.Release++
	if in.Exchange != "hodlhodl" || in.ContractID != v.contract || in.RequestID != v.requestID || v.released ||
		v.Balances.BankCents != paymentCents || v.Balances.EscrowSat != tradesim.PrincipalSat {
		return nil, errors.New("no matching paid escrow")
	}
	v.Receipts.BuyerSat += v.Balances.EscrowSat
	v.Balances.EscrowSat = 0
	v.Balances.ReserveSat -= dexFeeSat + tradesim.NetworkSat
	v.Receipts.DexSat = dexFeeSat
	v.Receipts.MinerSat += tradesim.NetworkSat
	v.released = true
	v.event("Released %d sat to the buyer · DEX and payout fees debited", v.Receipts.BuyerSat)
	if v.fault == "release-timeout" || v.fault == "release-unknown" {
		return nil, context.DeadlineExceeded
	}
	return &dexaccount.ReleaseResult{ReleaseTxID: v.txid(3)}, nil
}

func (v *venue) ReturnSecurityDeposit(_ context.Context, in dexaccount.SecurityDepositReturnInput) (*dexaccount.SecurityDepositReturnResult, error) {
	v.Calls.Refund++
	if !v.released || v.deposit() == 0 || v.Balances.DepositSat != v.deposit() || in.ContractID != v.contract ||
		in.RequestID != v.requestID || in.PoolAddress != poolAddress || in.Memo == "" {
		return nil, errors.New("invalid collateral return")
	}
	v.Balances.ReturningSat = v.Balances.DepositSat
	v.Balances.DepositSat = 0
	v.event("Synthetic security deposit return broadcast · awaiting confirmation")
	return &dexaccount.SecurityDepositReturnResult{Method: "onchain", TxID: v.txid(4)}, nil
}

func (v *venue) refund() error {
	if v.Balances.ReturningSat == 0 || v.Balances.ReturningSat != v.deposit() {
		return errors.New("no deposit return pending")
	}
	v.Receipts.RefundedSat = v.Balances.ReturningSat
	v.Balances.PoolSat += v.Balances.ReturningSat
	v.Balances.ReturningSat = 0
	v.event("Confirmed return of %d sat in collateral", v.Receipts.RefundedSat)
	return nil
}

func (v *venue) TransactionConfirmations(_ context.Context, hash string) (int, error) {
	if hash != v.txid(4) {
		return 0, errors.New("unknown collateral transaction")
	}
	if v.Receipts.RefundedSat > 0 {
		return 6, nil
	}
	return 0, nil
}

func (v *venue) GetContract(_ context.Context, id string) (*hodlhodl.Contract, error) {
	if id == "" || id != v.contract {
		return nil, errors.New("unknown contract")
	}
	status := hodlhodl.ContractInProgress
	if v.Balances.BankCents > 0 {
		status = hodlhodl.ContractPaid
	}
	if v.released {
		status = hodlhodl.ContractCompleted
	}
	if v.cancelled {
		status = hodlhodl.ContractCanceled
	}
	return &hodlhodl.Contract{ID: id, Status: status, OfferID: v.offer}, nil
}

// returnEscrow gives back the escrow of a cancelled contract to our wallet.
func (v *venue) returnEscrow() {
	v.refunded = true
	v.Balances.PoolSat += v.Balances.EscrowSat - tradesim.NetworkSat
	v.Receipts.MinerSat += tradesim.NetworkSat
	v.Balances.EscrowSat = 0
	v.event("HodlHodl returned the escrow · %d sat mining fee", tradesim.NetworkSat)
}

func (v *venue) FindRefund(_ context.Context, deposit string) (string, int64, error) {
	if !v.refunded || deposit != v.txid(2) {
		return "", 0, nil
	}
	return v.txid(5), tradesim.PrincipalSat - tradesim.NetworkSat, nil
}

func (*venue) LookupLightningPayment(context.Context, string) (string, bool, error) {
	return "", false, errors.New("this fixture only supports on-chain payments")
}

func (v *venue) IsContractCompleted(ctx context.Context, id string) (bool, error) {
	contract, err := v.GetContract(ctx, id)
	return err == nil && contract.Status == hodlhodl.ContractCompleted, err
}

func (v *venue) ConfirmedBalanceForAddress(_ context.Context, address string) (int64, error) {
	if address != poolAddress {
		return 0, errors.New("unknown address")
	}
	return v.Balances.PoolSat, nil
}

func (v *venue) PreviewSpotBuy(_ context.Context, amount float64, p pretrade.Params) error {
	if p.SpotBudget.MaxPrice < tradesim.PriceEUR || p.SpotBudget.QuantityBTC != amount {
		return errors.New("simulated buy exceeds spot budget")
	}
	return v.CheckSpotSize(amount)
}
func (v *venue) CheckHedgeSize(ctx context.Context, venue, _ string, size, _, _ float64) error {
	return v.CheckHedgeInstrument(ctx, venue, size)
}

func (v *venue) PrepareFunding(_ context.Context, address string, amount, maxFee, rate uint64, _ time.Time) (*lnd.PreparedFunding, error) {
	if maxFee < tradesim.NetworkSat || rate == 0 {
		return nil, errors.New("insufficient simulated miner budget")
	}
	return &lnd.PreparedFunding{Address: address, AmountSats: amount, FeeSats: tradesim.NetworkSat, TxID: v.txid(2)}, nil
}
func (v *venue) PublishPreparedFundingWithLabel(ctx context.Context, p lnd.PreparedFunding, label string, _ time.Time) error {
	_, err := v.SendOnChainWithLabel(ctx, p.Address, int64(p.AmountSats), 2, label)
	return err
}
func (*venue) ReleasePreparedFunding(context.Context, lnd.PreparedFunding) {}

// Matches the 0.001 BTC futures lot used by the Binance simulation.
func (*venue) HedgeSizeWithin(_ context.Context, _, _ string, maxBTC float64) (float64, error) {
	return cex.RoundDownToStep(maxBTC, 0.001), nil
}

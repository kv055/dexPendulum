//go:build tradesim

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"commons/tradesim"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/tradeflow"
)

type audit struct {
	Passed                                      bool
	Checks, Failures                            []string
	RealizedCents, BalanceDeltaCents, FeesCents int64
}

func (a *audit) check(ok bool, label string) {
	if ok {
		a.Checks = append(a.Checks, label)
	} else {
		a.Failures = append(a.Failures, label)
	}
}

// Compare independent sources: persisted trade receipts, venue movements and
// the change in all owned balances. BTC fees are valued at the fixed spot fill.
// The gross spot purchase already paid for the exchange withdrawal fee.
func (s *simulation) reconcile(tx *db.Transaction, q *db.ExecutionQuote) *audit {
	v := s.Venue
	b, r := v.Balances, v.Receipts
	a := &audit{}
	a.check(q.Route != nil && *q.Route == *s.Quote.Route && q.ID == s.Quote.ID && q.TransactionID == tx.ID && tx.ID == s.ID &&
		tx.DexOfferID == q.OfferID &&
		q.OfferID == v.offer && tx.TradeMode == s.Quote.Route.TradeMode && tx.FiatAmount == q.FiatAmount &&
		tx.PaymentMethod == q.PaymentMethod, "Quote bound to the executed trade")
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	var evidence db.ManualFiatEvidence
	a.check(json.Unmarshal(tx.DexFiatArrival, &evidence) == nil && evidence.Operator == "simulation-operator" &&
		evidence.Source == db.ManualFiatSource && !evidence.Timestamp.IsZero() &&
		!tx.DexBtcRelease.Before(evidence.Timestamp), "Operator confirmed payment before release")
	a.check(err == nil && meta.ContractID() == v.contract && meta.Execution["release_tx_id"] == v.txid(3) &&
		meta.ReleaseIntent == nil && tx.TransactionComplete && tx.Status == db.StatusDexPositionReleased &&
		!tx.DexBtcRelease.IsZero() && len(tx.DexFiatArrival) > 0 && b.BankCents == paymentCents &&
		v.released, "Fiat receipt, release and completion persisted")
	var relay db.CexToDexRelayDetails
	a.check(json.Unmarshal(tx.CexToDexWithdrawalTxDetails, &relay) == nil && relay.TxID == v.txid(2) &&
		relay.AmountSat == tradesim.PrincipalSat+v.deposit() && relay.FeeSat == tradesim.NetworkSat &&
		relay.DepositAddress == escrowAddress, "Escrow receipt matches funded output")
	type order struct {
		NothingBought string `json:"nothing_bought"`
		Spot          *cexaccount.SpotOrderResult
		Withdrawal    *tradeflow.WithdrawalResult
	}
	var trade order
	if v.full() {
		err = json.Unmarshal(tx.CexTransactionDetails, &trade)
		a.check(err == nil && meta.CexWithdrawal != nil && meta.CexWithdrawal.TxHash == v.txid(1) &&
			meta.CexWithdrawal.Confirmations >= 1 &&
			sats(tx.CexWithdrawalFee) == r.WithdrawalSat, "Confirmed exchange withdrawal persisted")
	} else {
		var refill struct {
			Attempts []order
			Return   *struct {
				Amount       float64 `json:"amount_btc"`
				Status, TxID string
			} `json:"security_deposit_return"`
		}
		err = json.Unmarshal(tx.BTCPoolRefillDetails, &refill)
		var filled []order
		for _, attempt := range refill.Attempts {
			if attempt.NothingBought == "" {
				filled = append(filled, attempt)
			}
		}
		if len(filled) == 1 {
			trade = filled[0]
		}
		a.check(err == nil && len(filled) == 1 && len(refill.Attempts) == v.Calls.Buy && tx.BTCPoolRefillStatus == "restored" &&
			sats(tx.BTCPoolTargetBTC) == initialPool, "One replacement purchase and a restored refill")
		if v.deposit() > 0 {
			a.check(refill.Return != nil && refill.Return.Status == "returned" && refill.Return.TxID == v.txid(4) &&
				sats(refill.Return.Amount) == v.deposit(), "Confirmed collateral return persisted")
		}
	}
	spot, wd := trade.Spot, trade.Withdrawal
	a.check(spot != nil && spot.Execution != nil && spot.Execution.OrderStatus == "filled" &&
		spot.OrderID == v.offer+"-buy" && sats(spot.Execution.FilledBTC) == r.PurchasedSat &&
		int64(math.Round(spot.Execution.FilledFiat*100)) == r.FilledCents &&
		int64(math.Round(spot.FeeInCurrency("EUR")*100)) == r.SpotFeeCents && wd != nil &&
		wd.WithdrawalID == v.offer+"-withdraw" && wd.ClientRequestID == v.withdrawalKey && wd.WalletAddress == poolAddress &&
		sats(wd.AmountBTC) == v.gross() && v.proved, "Spot and withdrawal receipts match venue records")
	a.check(b.PoolSat == initialPool && b.ReserveSat == initialReserve-r.MinerSat-r.DexSat+v.replacedFee() && b.SpotSat == 0 &&
		b.PendingSat == 0 && b.EscrowSat == 0 && b.ReturningSat == 0 && b.DepositSat == 0 &&
		r.RefundedSat == r.PostedSat && r.PostedSat == v.deposit(), "Pool restored and all collateral returned")
	a.check(r.PurchasedSat == v.gross() && r.BuyerSat == tradesim.PrincipalSat &&
		initialPool+initialReserve+r.PurchasedSat == b.PoolSat+b.ReserveSat+r.WithdrawalSat+r.MinerSat+r.DexSat+r.BuyerSat, "Every satoshi accounted for")
	hedgeOK := v.Calls.Close == 0 && v.open == nil && v.close == nil && len(tx.CexCounterPositionOpenDetails) == 0 &&
		len(tx.CexCounterPositionCloseDetails) == 0 && r.HedgePnLCents == 0
	if v.full() {
		var closeProof struct {
			Closed   float64 `json:"closed_btc"`
			Residual float64 `json:"residual_btc"`
		}
		hedgeOK = v.Calls.Close == 1 && v.open != nil && v.close != nil && v.open.FilledBTC == v.close.FilledBTC &&
			len(tx.CexCounterPositionOpenDetails) > 0 &&
			json.Unmarshal(tx.CexCounterPositionCloseDetails, &closeProof) == nil &&
			sats(closeProof.Closed) == tradesim.PrincipalSat && closeProof.Residual == 0 &&
			r.HedgePnLCents == (tradesim.PriceEUR-closePriceEUR)*tradesim.PrincipalSat/1e6
	}
	a.check(hedgeOK && b.ShortSat == 0 && b.LockedCents == 0, "No residual futures exposure or locked margin")
	hedgeFees := r.OpenFeeCents + r.CloseFeeCents + r.FundingCents
	expectedHedgeFees := int64(0)
	if v.full() {
		expectedHedgeFees = valueCents(tradesim.HedgeSat)
	}
	a.check(r.FilledCents == valueCents(v.gross()) && r.SpotFeeCents == (r.FilledCents*tradesim.SpotBPS+5000)/10000 &&
		r.WithdrawalSat == tradesim.WithdrawalSat && r.DexSat == dexFeeSat && r.MinerSat == 2*tradesim.NetworkSat &&
		hedgeFees == expectedHedgeFees &&
		r.OpenFeeCents == expectedHedgeFees*4/10 && r.CloseFeeCents == expectedHedgeFees/2 && r.FundingCents == expectedHedgeFees/10, "Spot, withdrawal, mining, DEX and futures costs included")
	a.check(b.CashCents == initialCash-r.FilledCents-r.SpotFeeCents && b.MarginCents == initialMargin+r.HedgePnLCents-hedgeFees, "Cash and margin reconcile independently")
	a.FeesCents = r.SpotFeeCents + hedgeFees + valueCents(r.WithdrawalSat+r.MinerSat+r.DexSat)
	a.RealizedCents = paymentCents - r.FilledCents - r.SpotFeeCents + r.HedgePnLCents - hedgeFees - valueCents(r.MinerSat+r.DexSat-v.replacedFee())
	deltaSat := b.PoolSat + b.ReserveSat + b.SpotSat + b.PendingSat + b.DepositSat + b.EscrowSat + b.ReturningSat - initialPool - initialReserve
	a.BalanceDeltaCents = b.BankCents + b.CashCents + b.MarginCents + b.LockedCents - initialCash - initialMargin + valueCents(deltaSat)
	a.check(a.RealizedCents == a.BalanceDeltaCents &&
		a.RealizedCents == paymentCents-valueCents(tradesim.PrincipalSat)-a.FeesCents+r.HedgePnLCents, "Realized profit matches the balance change")
	a.Passed = len(a.Failures) == 0
	return a
}

// In --check, corrupt copies of the just-settled records. These negative
// controls must fail independently, without altering the database or wallet.
func (s simulation) checkDiscrepancies() error {
	tx, err := s.repo.GetTransaction(s.ID)
	if err != nil {
		return err
	}
	q, err := s.repo.LoadExecutionQuote(context.Background(), s.Quote.ID)
	if err != nil {
		return err
	}
	original := *s.Venue
	for name, change := range map[string]func(*venue, *db.Transaction){
		"missing satoshi":          func(v *venue, _ *db.Transaction) { v.Balances.PoolSat-- },
		"missing cent":             func(v *venue, _ *db.Transaction) { v.Balances.CashCents-- },
		"open short":               func(v *venue, _ *db.Transaction) { v.Balances.ShortSat++ },
		"extra hedge close":        func(v *venue, _ *db.Transaction) { v.Calls.Close++ },
		"omitted mining fee":       func(v *venue, _ *db.Transaction) { v.Receipts.MinerSat = 0 },
		"incorrect deposit refund": func(v *venue, _ *db.Transaction) { v.Receipts.RefundedSat++ },
		"wrong funding fee": func(_ *venue, row *db.Transaction) {
			var receipt db.CexToDexRelayDetails
			_ = json.Unmarshal(row.CexToDexWithdrawalTxDetails, &receipt)
			receipt.FeeSat++
			row.CexToDexWithdrawalTxDetails, _ = json.Marshal(receipt)
		},
		"missing escrow receipt": func(_ *venue, row *db.Transaction) { row.CexToDexWithdrawalTxDetails = nil },
		"missing fiat evidence":  func(_ *venue, row *db.Transaction) { row.DexFiatArrival = nil },
	} {
		v, row := original, *tx
		change(&v, &row)
		s.Venue = &v
		if s.reconcile(&row, q).Passed {
			return fmt.Errorf("audit missed %s", name)
		}
	}
	return nil
}

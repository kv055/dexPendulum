package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

// A failure signal stops unwinding. Only positive return evidence authorizes
// the separate, single-shot replacement short. Disputes can pay either party.
func (h *HealthChecker) refundReview(ctx context.Context, tx *db.Transaction, reason string) error {
	return errors.Join(h.flagForReview(ctx, tx, reason), h.notifyAnomalyPeriodic(ctx, tx, fmt.Sprintf("tx-%d", tx.ID), "refund_hedge", reason,
		fmt.Sprintf("tx=%d venue=%s; reconcile returned BTC and futures before resuming", tx.ID, tx.Dex), hedgeCloseRealertInterval))
}

func (h *HealthChecker) handleBisqFailure(ctx context.Context, tx *db.Transaction, trade *bisq.Trade) error {
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	plan := meta.BisqExecution
	if !hedgeCloseVerified(tx) || plan == nil || trade.TradeID != meta.ContractID() || trade.PayoutTxID == "" || trade.DepositTxID == "" ||
		trade.TradeAmountSats == 0 || trade.TradeAmountSats != plan.TradeAmountSats || plan.SecurityDepositSats == 0 ||
		trade.IsPaymentReceivedMessageSent {
		return h.refundReview(ctx, tx, "Bisq failure or dispute; no verified refund, hedge unchanged")
	}
	if deposit := dexaccount.StringField(meta.Execution, "deposit_tx_id"); deposit != "" && deposit != trade.DepositTxID {
		return h.refundReview(ctx, tx, "Bisq deposit identity changed")
	}
	var contract struct {
		Address string `json:"takerPayoutAddressString"`
	}
	wallet, wok := h.bisq.(interface {
		FundingAddressConfirmedSats(context.Context, string) (int64, error)
	})
	chain, cok := h.btc.(interface {
		ProveRefund(context.Context, string, string, uint64, string) (*bitcoin.FundingProof, error)
	})
	if !wok || !cok || json.Unmarshal([]byte(trade.ContractAsJSON), &contract) != nil || contract.Address == "" {
		return h.refundReview(ctx, tx, "Bisq refund destination cannot be verified")
	}
	// A normal seller payout of just the security deposit is not a refund.
	minimum := max(plan.TradeAmountSats, plan.SecurityDepositSats+1)
	proof, err := chain.ProveRefund(ctx, trade.PayoutTxID, contract.Address, minimum, trade.DepositTxID)
	if err != nil || proof == nil || proof.TxID != trade.PayoutTxID || proof.Address != contract.Address || proof.Confirmations < 1 || proof.AmountSats < minimum {
		return h.refundReview(ctx, tx, "Bisq refund lacks a confirmed escrow spend to our payout address")
	}
	balance, err := wallet.FundingAddressConfirmedSats(ctx, contract.Address)
	if err != nil || balance <= 0 || uint64(balance) < minimum {
		return h.refundReview(ctx, tx, "Bisq wallet has not confirmed the returned BTC")
	}
	return h.openRefundHedge(ctx, tx, meta, "bisq:"+proof.TxID, min(proof.AmountSats, uint64(balance)))
}

func roboSaleActive(pos *robosats.Position, ref string) bool {
	if pos == nil || pos.ID == "" || !(ref == pos.ID || strings.HasSuffix(ref, ":"+pos.ID)) || !pos.IsSeller || !pos.IsTaker {
		return false
	}
	switch pos.Status {
	case robosats.StatusSendingFiat, robosats.StatusFiatSent:
		return pos.EscrowLocked
	case robosats.StatusSendingSats, robosats.StatusSuccessfulTrade, robosats.StatusFailedLightning:
		return true
	}
	return false
}

func (h *HealthChecker) handleRoboFailure(ctx context.Context, tx *db.Transaction, ref string, pos *robosats.Position) error {
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return err
	}
	var relay db.CexToDexRelayDetails
	wallet, ok := h.robosats.(interface {
		RoboSatsEscrowReturned(context.Context, uint, string, string, int64) error
	})
	if !ok || !hedgeCloseVerified(tx) || pos.ID == "" || !(ref == pos.ID || strings.HasSuffix(ref, ":"+pos.ID)) || pos.ID != dexaccount.StringField(meta.Execution, "position_id") ||
		json.Unmarshal(tx.CexToDexWithdrawalTxDetails, &relay) != nil || relay.AmountSat <= 0 || relay.PaymentHash == "" ||
		relay.PaymentHash != dexaccount.StringField(meta.Execution, "payment_hash") {
		return h.refundReview(ctx, tx, "RoboSats cancellation; escrow return unverified, hedge unchanged")
	}
	if err := wallet.RoboSatsEscrowReturned(ctx, tx.ID, ref, relay.PaymentHash, relay.AmountSat); err != nil {
		return h.refundReview(ctx, tx, "RoboSats cancellation; LND has not confirmed escrow return")
	}
	return h.openRefundHedge(ctx, tx, meta, "lnd:"+relay.PaymentHash, uint64(relay.AmountSat))
}

type refundExchange interface {
	accountHedgeCloseSource
	CheckHedgeInstrumentForAccount(context.Context, string, string, float64, *db.HedgeAccountIdentity) error
	CheckHedgeMarginForAccount(context.Context, string, string, float64, float64, float64, *db.HedgeAccountIdentity) error
	OpenHedgeForAccount(context.Context, string, string, string, float64, float64, string, *db.HedgeAccountIdentity) (*cexaccount.HedgeOpenResult, error)
}

func (h *HealthChecker) saveRefund(tx *db.Transaction, meta db.DexOfferMeta, reason string) error {
	raw, err := db.MarshalDexOfferCreation(meta)
	if err != nil {
		return err
	}
	// The versioned update also fences concurrent fiat confirmation. Once in
	// review neither fiat matching nor the release worker may advance the sale.
	next := *tx
	next.DexOfferCreation = raw
	next.SetStatus(db.StatusTransactionNeedsReview, reason)
	if err := h.repo.UpdateTransaction(&next); err != nil {
		return err
	}
	*tx = next
	return nil
}

func (h *HealthChecker) openRefundHedge(ctx context.Context, tx *db.Transaction, meta db.DexOfferMeta, proof string, returned uint64) error {
	leg, err := hedgeOpenLegOf(tx)
	client, ok := h.hedge.(refundExchange)
	if err != nil || leg == nil || !ok || !leg.account.IsPinned() || leg.instrument == "" || leg.venue != "binance_futures" ||
		leg.side != "short" || tx.Direction != "bid" || tx.Status != db.StatusDexPositionTaken || tx.TransactionComplete || tx.ID == 0 ||
		meta.RefundHedge != nil || meta.ReleaseIntent != nil || !tx.DexBtcRelease.IsZero() || !hedgeCloseVerified(tx) ||
		hasFiatEvidence(tx) || proof == "" || returned == 0 || math.Round(leg.sizeBTC*1e8) > float64(returned) {
		return h.refundReview(ctx, tx, "Returned BTC requires manual hedge reconciliation")
	}
	// Never let an unaccounted prior close consume a new short.
	_, pending, working, absent := h.reconcileCloseFills(ctx, leg, meta.HedgeCloseAttempts)
	if pending || working || len(absent) != 0 {
		return h.refundReview(ctx, tx, "Previous hedge close remains unresolved")
	}
	lev := 1.0
	if meta.ResolvedRoute != nil && meta.ResolvedRoute.Leverage >= 1 {
		lev = meta.ResolvedRoute.Leverage
	}
	if err = client.CheckHedgeInstrumentForAccount(ctx, leg.venue, leg.instrument, leg.sizeBTC, leg.account); err == nil {
		err = client.CheckHedgeMarginForAccount(ctx, leg.venue, leg.instrument, leg.sizeBTC, lev, 0, leg.account)
	}
	if err != nil {
		return errors.Join(err, h.refundReview(ctx, tx, "Refund hedge instrument or margin check failed"))
	}
	live, err := h.liveHedgeLegPosition(ctx, leg)
	if err != nil || !hedgeLiveFlat(live) {
		return errors.Join(err, h.refundReview(ctx, tx, "Refund hedge requires a verified flat account"))
	}
	recovery := &db.RefundHedge{Proof: proof, ClientOrderID: fmt.Sprintf("tf-%d-r1", tx.ID), SizeBTC: leg.sizeBTC, StartedAt: h.nowTime().UTC()}
	meta.RefundHedge = recovery
	if err = h.saveRefund(tx, meta, "Returned BTC: replacement hedge pending verification"); err != nil {
		return err
	}
	res, placeErr := client.OpenHedgeForAccount(ctx, leg.venue, leg.instrument, "short", leg.sizeBTC, lev, recovery.ClientOrderID, leg.account)
	if res != nil && res.OrderID != "" {
		recovery.OrderID = res.OrderID
		if err = h.saveRefund(tx, meta, "Returned BTC: replacement hedge pending verification"); err != nil {
			return err
		}
	}
	return errors.Join(placeErr, h.reconcileRefundHedge(ctx, tx, meta))
}

func hasFiatEvidence(tx *db.Transaction) bool {
	raw := strings.TrimSpace(string(tx.DexFiatArrival))
	return raw != "" && raw != "null" && raw != "{}"
}

// Reconciliation is read-only at the exchange, even after an unknown result,
// a restart between intent and send, or an operator closing the replacement.
func (h *HealthChecker) reconcileRefundHedge(ctx context.Context, tx *db.Transaction, meta db.DexOfferMeta) error {
	r := meta.RefundHedge
	leg, err := hedgeOpenLegOf(tx)
	if err != nil || leg == nil || h.hedge == nil || !leg.account.IsPinned() || r == nil || r.ClientOrderID != fmt.Sprintf("tf-%d-r1", tx.ID) || r.Proof == "" ||
		leg.venue != "binance_futures" || leg.side != "short" || !hedgeCloseVerified(tx) || tx.Status != db.StatusTransactionNeedsReview || r.SizeBTC != leg.sizeBTC {
		return h.refundReview(ctx, tx, "Invalid refund hedge identity; inspect manually")
	}
	order, err := h.queryHedgeLegOrder(ctx, leg, r.OrderID, r.ClientOrderID)
	if err != nil || order == nil || order.ClientOrderID != r.ClientOrderID || order.OrderID == "" || (r.OrderID != "" && r.OrderID != order.OrderID) ||
		order.Side != "short" || order.Status != "filled" || !(math.Abs(order.FilledBTC-r.SizeBTC) <= 1e-12) {
		return errors.Join(err, h.refundReview(ctx, tx, "Replacement hedge not confirmed; no automatic resubmission"))
	}
	live, err := h.liveHedgeLegPosition(ctx, leg)
	if err != nil || live == nil || live.Side != "short" || !(math.Abs(live.SizeBTC-r.SizeBTC) <= 1e-12) {
		return errors.Join(err, h.refundReview(ctx, tx, "Returned BTC hedge no longer matches live exposure"))
	}
	const reason = "Returned BTC hedged; manage the replacement short and BTC together"
	if !r.Verified {
		r.Verified = true
		r.OrderID = order.OrderID
		if err = h.saveRefund(tx, meta, reason); err != nil {
			return err
		}
	}
	return h.notifyAnomalyPeriodic(ctx, tx, r.ClientOrderID, "refund_hedge_open", reason, fmt.Sprintf("tx=%d %s %.8f BTC order=%s", tx.ID, leg.instrument, r.SizeBTC, r.OrderID), 15*time.Minute)
}

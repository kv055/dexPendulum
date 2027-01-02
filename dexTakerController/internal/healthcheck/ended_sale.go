package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"dexTakerController/internal/bitcoin"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
)

// This file is the only code that decides what happens to the hedge after an offer was
// taken. The rule is in docs/exchange-rules.md, and TestEndedSale checks it for every
// DEX. A DEX only answers how its trade stands and whether the BTC came back.

// refundFeeSats is how much smaller than the sale a refund may be, for the mining fee.
const refundFeeSats = 10_000

// sale is how a trade stands on the DEX after its offer was taken.
type sale struct {
	// running means that the BTC is sold, so its hedge can be closed.
	running bool
	// problem is why the trade stopped, or "" if it did not. It must read the same on
	// every check, because a new text is a new alert. Changing parts belong in detail.
	problem, detail string
	// settling means that the DEX already releases the BTC to the buyer.
	settling bool
	// returned looks for proof that the BTC came back to us.
	returned func(context.Context) (returnedBTC, error)
	// followUp is what else this DEX needs while the trade did not stop.
	followUp func() error
}

type returnedBTC struct {
	sats  int64 // 0 while there is no proof
	proof string
}

func (b returnedBTC) covers(btc float64) bool {
	return b.sats > 0 && float64(b.sats+refundFeeSats) >= math.Round(btc*1e8)
}

// WalletSource reads our own Bitcoin and Lightning wallet.
type WalletSource interface {
	LookupLightningPayment(ctx context.Context, paymentHash string) (status string, found bool, err error)
	FindRefund(ctx context.Context, depositTxID string) (txid string, amountSat int64, err error)
}

// followSale closes the hedge while the sale runs, and applies the rule for a trade
// that stopped. It leaves everything alone if the DEX does not answer.
func (h *HealthChecker) followSale(ctx context.Context, tx *db.Transaction) error {
	id, err := dexContractID(tx)
	if err != nil {
		return err
	}
	s, err := h.readSale(ctx, tx, id)
	if err != nil {
		return err
	}
	if s.problem != "" {
		return h.saleStopped(ctx, tx, id, s)
	}
	var errs []error
	if s.running {
		errs = append(errs, h.unwindTakenHedge(ctx, tx))
	}
	if s.followUp != nil {
		errs = append(errs, s.followUp())
	}
	return errors.Join(errs...)
}

func (h *HealthChecker) readSale(ctx context.Context, tx *db.Transaction, id string) (*sale, error) {
	switch tx.Dex {
	case db.DexBisq:
		return h.bisqSale(ctx, tx, id)
	case db.DexRoboSats:
		return h.roboSatsSale(ctx, tx, id)
	case db.DexHodlHodl:
		return h.hodlHodlSale(ctx, tx, id)
	case db.DexPeachBitcoin:
		return h.peachSale(ctx, tx, id)
	case db.DexMostro:
		return h.mostroSale(ctx, tx)
	case db.DexBisq2:
		return h.bisq2Sale(ctx, tx, id)
	default:
		return nil, fmt.Errorf("unknown DEX %q", tx.Dex)
	}
}

// SaleProblem is why the DEX ended a trade, or "" while its sale goes on. It changes
// nothing. A refill asks before it buys BTC for the trade.
func (h *HealthChecker) SaleProblem(ctx context.Context, tx *db.Transaction) (string, error) {
	id, err := dexContractID(tx)
	if err != nil {
		return "", err
	}
	s, err := h.readSale(ctx, tx, id)
	switch {
	case err != nil:
		return "", err
	case s.settling || saleSettling(tx):
		return "", nil
	case s.problem == "" && !s.running && s.returned == nil:
		return "", fmt.Errorf("%s is not connected", tx.Dex)
	}
	return s.problem, nil
}

func (h *HealthChecker) saleStopped(ctx context.Context, tx *db.Transaction, id string, s *sale) error {
	tell := func(kind, text string) error {
		detail := strings.TrimSpace(fmt.Sprintf("tx=%d fiat=%.2f %s %s", tx.ID, tx.FiatAmount, tx.FiatCurrency, s.detail))
		return errors.Join(h.flagForReview(ctx, tx, s.problem),
			h.notifyAnomalyOnce(ctx, tx, id, kind+": "+s.problem, "Your turn: "+s.problem, text+"\n"+detail))
	}
	stop := func(kind, text string) error {
		if err := tell(kind, text); err != nil {
			return err
		}
		next := *tx
		next.SetStatus(db.StatusTransactionNeedsReview, s.problem+". "+text)
		if err := h.repo.UpdateTransaction(&next); err != nil {
			return err
		}
		*tx = next
		return nil
	}

	leg, err := hedgeOpenLegOf(tx)
	switch {
	case err != nil:
		return tell("hedge unreadable", fmt.Sprintf("The saved hedge cannot be read (%v). Check the futures account and settle the trade on the DEX", err))
	case leg == nil && tx.TradeMode != "hedgeless_double_collateral":
		return tell("no hedge", "The trade has no hedge. Settle it on the DEX")
	case leg == nil && (s.settling || saleSettling(tx)):
		return tell("settling", "The buyer's payment has arrived. Settle the trade on the DEX")
	case leg == nil:
		back, err := s.returned(ctx)
		refill, done := refillNote(tx)
		switch {
		case err != nil || !back.covers(tx.CexBitcoinAmount):
			return errors.Join(err, tell("not back", "The BTC is not back. The program keeps checking. Settle the trade on the DEX. "+refill))
		case !done:
			return tell("back, refill running", "The BTC came back. "+refill)
		}
		return stop("back", fmt.Sprintf("The BTC came back. %s. Then close this trade", refill))
	case s.settling || saleSettling(tx):
		return tell("settling", "The buyer's payment has arrived, so the program does not change the hedge. Settle the trade on the DEX")
	}
	closed, err := h.hedgeClosed(ctx, tx, false)
	if err != nil {
		return errors.Join(err, tell("hedge unknown", fmt.Sprintf("It is not known yet whether the hedge is closed (%v). The program keeps checking", err)))
	}

	back, err := s.returned(ctx)
	enough := back.covers(leg.sizeBTC)
	switch {
	case enough && closed:
		if err := h.hedgeReturnedBTC(ctx, tx, back.proof); err != nil {
			return errors.Join(err, tell("new hedge failed", fmt.Sprintf("UNHEDGED: %.8f BTC came back, but the new hedge could not be started (%v). The program keeps trying", leg.sizeBTC, err)))
		}
		return nil // The new hedge tells the operator how it went.
	case enough:
		text := fmt.Sprintf("%.8f BTC came back, and its hedge on %s is still open. Sell the BTC and close the hedge together, then close this trade", leg.sizeBTC, leg.venue)
		return stop("back", text)
	}

	kind, text := "not back", "The BTC is not back"
	if back.sats > 0 {
		kind, text = "partly back", fmt.Sprintf("Only %.8f of %.8f BTC came back", float64(back.sats)/1e8, leg.sizeBTC)
	}
	if err != nil {
		text += fmt.Sprintf(" as far as known (%v)", err)
	}
	if closed {
		text += ". Its hedge is closed, and no new one is opened before the BTC is back"
	} else {
		kind += ", hedge open"
		text += ". Its hedge stays open"
	}
	return errors.Join(err, tell(kind, text+". The program keeps checking. Settle the trade on the DEX"))
}

// refillNote is what the operator should know about the BTC that the program buys back
// for a trade without a hedge. done means that it buys and sends nothing more.
func refillNote(tx *db.Transaction) (note string, done bool) {
	switch tx.BTCPoolRefillStatus {
	case "pending", "spot_buy_pending", "spot_bought", "withdrawal_initiated":
		return "The program is still busy with the BTC that it buys back for this trade", false
	case "awaiting_security_deposit", "restored":
		return fmt.Sprintf("The program already bought %.8f BTC back for this trade, so you have that much too much once the DEX returns its BTC. Sell it if you don't want to keep it", tx.CexBitcoinAmount), true
	}
	return "The program stopped buying the BTC back. Check how much of it was bought and sell that if you don't want to keep it", true
}

// hedgeReturnedBTC starts or continues the new hedge.
func (h *HealthChecker) hedgeReturnedBTC(ctx context.Context, tx *db.Transaction, proof string) error {
	if h.recoverer == nil {
		return errors.New("no exchange access is configured")
	}
	return h.recoverer.HedgeReturnedBTC(ctx, tx, proof)
}

// saleSettling reports whether the buyer paid or gets the BTC, so it is not ours to hedge.
func saleSettling(tx *db.Transaction) bool {
	arrival := strings.TrimSpace(string(tx.DexFiatArrival))
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	return err != nil || meta.ReleaseIntent != nil || !tx.DexBtcRelease.IsZero() || tx.Status == db.StatusDexFiatHasArrived ||
		(arrival != "" && arrival != "null" && arrival != "{}")
}

// ---- Proof that the BTC came back ----

func (h *HealthChecker) ourWallet() (WalletSource, error) {
	if h.Wallet != nil {
		if w := h.Wallet(); w != nil {
			return w, nil
		}
	}
	return nil, errors.New("our wallet is not connected")
}

func savedRelay(tx *db.Transaction) (relay db.CexToDexRelayDetails, err error) {
	if len(tx.CexToDexWithdrawalTxDetails) > 0 {
		err = json.Unmarshal(tx.CexToDexWithdrawalTxDetails, &relay)
	}
	return relay, err
}

// refundOnChain is for a DEX that held our on-chain deposit: our wallet has a confirmed
// transaction that spends it.
func (h *HealthChecker) refundOnChain(tx *db.Transaction) func(context.Context) (returnedBTC, error) {
	return func(ctx context.Context) (returnedBTC, error) {
		relay, err := savedRelay(tx)
		if err != nil {
			return returnedBTC{}, err
		}
		if relay.TxID == "" {
			return returnedBTC{}, errors.New("the deposit of this trade is not saved")
		}
		wallet, err := h.ourWallet()
		if err != nil {
			return returnedBTC{}, err
		}
		txid, sats, err := wallet.FindRefund(ctx, relay.TxID)
		return returnedBTC{sats, "onchain:" + txid}, err
	}
}

// refundLightning is for a DEX that locks a Lightning payment: once it failed, the BTC
// never left us. The DEX cancelling the trade is no proof.
func (h *HealthChecker) refundLightning(tx *db.Transaction) func(context.Context) (returnedBTC, error) {
	return func(ctx context.Context) (returnedBTC, error) {
		relay, err := savedRelay(tx)
		if err != nil {
			return returnedBTC{}, err
		}
		meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil {
			return returnedBTC{}, err
		}
		if relay.PaymentHash == "" || relay.PaymentHash != dexaccount.StringField(meta.Execution, "payment_hash") {
			return returnedBTC{}, errors.New("the locked payment of this trade is not saved")
		}
		wallet, err := h.ourWallet()
		if err != nil {
			return returnedBTC{}, err
		}
		status, _, err := wallet.LookupLightningPayment(ctx, relay.PaymentHash)
		if err != nil || status != "FAILED" {
			return returnedBTC{}, err
		}
		return returnedBTC{relay.AmountSat, "lightning:" + relay.PaymentHash}, nil
	}
}

// neverSent is for a DEX that gets the BTC only after the buyer paid.
func neverSent(tx *db.Transaction) func(context.Context) (returnedBTC, error) {
	return func(context.Context) (returnedBTC, error) {
		meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil {
			return returnedBTC{}, err
		}
		_, started := meta.Execution["relay_intent"]
		_, paid := meta.Execution["bisq2_fiat_confirmed"]
		if started || paid || len(tx.CexToDexWithdrawalTxDetails) > 0 || meta.ResolvedRoute == nil {
			return returnedBTC{}, nil
		}
		return returnedBTC{int64(math.Round(meta.ResolvedRoute.BTCAmount * 1e8)), "never sent"}, nil
	}
}

// refundBisq needs a confirmed payout from the trade's own deposit to our payout address,
// and the Bisq wallet must show it.
func (h *HealthChecker) refundBisq(tx *db.Transaction, trade *bisq.Trade) func(context.Context) (returnedBTC, error) {
	return func(ctx context.Context) (returnedBTC, error) {
		if trade.PayoutTxID == "" {
			return returnedBTC{}, nil
		}
		meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil {
			return returnedBTC{}, err
		}
		plan, deposit := meta.BisqExecution, dexaccount.StringField(meta.Execution, "deposit_tx_id")
		if plan == nil || plan.TradeAmountSats == 0 || plan.TradeAmountSats != trade.TradeAmountSats || plan.SecurityDepositSats == 0 ||
			trade.TradeID != meta.ContractID() || trade.DepositTxID == "" || (deposit != "" && deposit != trade.DepositTxID) {
			return returnedBTC{}, errors.New("the Bisq trade does not match the saved one")
		}
		var contract struct {
			Address string `json:"takerPayoutAddressString"`
		}
		wallet, hasWallet := h.bisq.(interface {
			FundingAddressConfirmedSats(context.Context, string) (int64, error)
		})
		chain, hasChain := h.btc.(interface {
			ProveRefund(context.Context, string, string, uint64, string) (*bitcoin.FundingProof, error)
		})
		if !hasWallet || !hasChain || json.Unmarshal([]byte(trade.ContractAsJSON), &contract) != nil || contract.Address == "" {
			return returnedBTC{}, errors.New("the payout address cannot be checked")
		}
		// A normal payout to the seller is just the security deposit, which is no refund.
		minimum := max(plan.TradeAmountSats, plan.SecurityDepositSats+1)
		proof, err := chain.ProveRefund(ctx, trade.PayoutTxID, contract.Address, minimum, trade.DepositTxID)
		if err != nil {
			return returnedBTC{}, err
		}
		if proof == nil || proof.TxID != trade.PayoutTxID || proof.Address != contract.Address || proof.Confirmations < 1 {
			return returnedBTC{}, nil
		}
		balance, err := wallet.FundingAddressConfirmedSats(ctx, contract.Address)
		return returnedBTC{min(int64(proof.AmountSats), balance), "bisq:" + proof.TxID}, err
	}
}

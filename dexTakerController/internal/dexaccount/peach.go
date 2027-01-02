package dexaccount

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"commons/offerprice"
	"commons/peach"
	"dexTakerController/internal/releaseerr"
)

// ErrPeachAwaitingBuyerPaymentMade is returned by Releaser.Release when the
// buyer has not yet marked payment made in Peach (so the buyer's Escrow V4
// releaseTx and MuSig2 public nonce are not on the contract yet). Because no
// confirm call was sent, dexrelease clears ReleaseIntent and retries cleanly.
var ErrPeachAwaitingBuyerPaymentMade = errors.New("peach: buyer has not marked payment made yet")

// PeachFactory resolves the active Peach API client (supporting hot-reloaded
// DB credentials without requiring a taker restart).
type PeachFactory func(ctx context.Context) (*peach.Client, error)

// PeachReturnAddressFunc returns an on-chain Bitcoin address controlled by us
// (e.g. from the LND hub) where a canceled Peach Escrow V4 refunds to.
type PeachReturnAddressFunc func(ctx context.Context) (string, error)

// PeachPayoutInfoLoader loads local receiving-account payout details for a
// canonical payment method name and the trade's fiat currency.
type PeachPayoutInfoLoader interface {
	GetPeachAccountPayoutInfo(ctx context.Context, paymentMethodName, currency string) (*peach.AccountPayoutInfo, error)
}

// PeachRawTxFetcher fetches raw Bitcoin transaction hex to verify the Escrow V4
// funding output before signing the MuSig2 release.
type PeachRawTxFetcher interface {
	FetchTransactionHex(ctx context.Context, txid string) (string, error)
}

func (t *Taker) peachClient(ctx context.Context) (*peach.Client, error) {
	if t == nil {
		return nil, fmt.Errorf("peach client is not configured")
	}
	if t.peachFactory != nil {
		return t.peachFactory(ctx)
	}
	if t.peach != nil {
		return t.peach, nil
	}
	return nil, fmt.Errorf("peach client is not configured")
}

func (t *Taker) peachPayoutLoader() PeachPayoutInfoLoader {
	if t.peachPayout != nil {
		return t.peachPayout
	}
	if t.repo != nil {
		return t.repo
	}
	return nil
}

func (t *Taker) takePeach(ctx context.Context, in OfferInput) (*TakeResult, error) {
	client, err := t.peachClient(ctx)
	if err != nil {
		return nil, err
	}
	if client == nil || client.Identity() == nil {
		return nil, fmt.Errorf("peach client is not configured")
	}
	loader := t.peachPayoutLoader()
	if loader == nil {
		return nil, fmt.Errorf("peach: payout account store is not configured")
	}
	if t.peachReturnAddr == nil {
		return nil, fmt.Errorf("peach: return address source is not configured")
	}

	offerID := strings.TrimPrefix(strings.TrimSpace(in.OfferID), offerprice.PeachBidPrefix)
	buyOfferID, err := peach.ParseNumericOfferID(offerID)
	if err != nil {
		return nil, err
	}
	currency := strings.ToUpper(strings.TrimSpace(in.FiatCurrency))
	if currency == "" {
		return nil, fmt.Errorf("peach: fiat currency is required")
	}
	paymentMethod := strings.TrimSpace(in.PaymentMethod)
	if paymentMethod == "" {
		return nil, fmt.Errorf("peach: payment method is required")
	}

	selfUser, err := client.EnsurePGPRegistered(ctx)
	if err != nil {
		return nil, fmt.Errorf("peach: ensure PGP registered: %w", err)
	}

	buyOffer, err := client.GetBuyOfferByID(ctx, offerID)
	if err != nil {
		return nil, fmt.Errorf("peach: fetch buy offer %s: %w", offerID, err)
	}
	if buyOffer == nil || buyOffer.AmountSats <= 0 {
		return nil, fmt.Errorf("peach: buy offer %s is unavailable", offerID)
	}
	if wantSats := BTCToSats(in.BTCAmount); buyOffer.ID != buyOfferID || buyOffer.AmountSats != wantSats || !(in.FiatAmount > 0) || math.IsInf(in.FiatAmount, 0) {
		return nil, fmt.Errorf("peach: buy offer %s amount %d sats does not match confirmed %d sats", offerID, buyOffer.AmountSats, wantSats)
	}
	peachMethod, err := peach.MatchOfferPaymentMethod(paymentMethod, currency, buyOffer.MeansOfPayment)
	if err != nil {
		return nil, err
	}

	acctInfo, err := loader.GetPeachAccountPayoutInfo(ctx, paymentMethod, currency)
	if err != nil {
		return nil, fmt.Errorf("peach: load payout info for %q: %w", paymentMethod, err)
	}
	if acctInfo == nil {
		return nil, fmt.Errorf("peach: payment method %q is not linked to an active receiving account", paymentMethod)
	}
	payoutData, err := peach.BuildPaymentDataFromAccount(peachMethod, *acctInfo)
	if err != nil {
		return nil, fmt.Errorf("peach: %w", err)
	}

	buyerUser, err := client.GetPublicUser(ctx, buyOffer.UserID)
	if err != nil {
		return nil, fmt.Errorf("peach: fetch buyer %s: %w", buyOffer.UserID, err)
	}
	if buyerUser == nil || buyerUser.ID == "" || buyerUser.ID != buyOffer.UserID || selfUser == nil || selfUser.ID != client.Identity().UserID() {
		return nil, fmt.Errorf("peach: inconsistent buyer or seller identity")
	}
	bundle, err := client.Identity().EncryptPaymentDataForTrade(
		peachMethod, payoutData, acctInfo.BankCountry, selfUser.PublicUser, *buyerUser,
	)
	if err != nil {
		return nil, err
	}

	canInstant, err := client.CanPerformInstantTradeWithBuyOffer(ctx, offerID)
	if err != nil {
		return nil, fmt.Errorf("peach: check instant trade eligibility for offer %s: %w", offerID, err)
	}

	terms := peachSale{Offer: buyOfferID, Buyer: buyOffer.UserID, Seller: client.Identity().UserID(), Amount: buyOffer.AmountSats, Minimum: in.FiatAmount, Method: peachMethod, Currency: currency}
	if canInstant {
		contract, err := client.PerformInstantTradeWithBuyOffer(ctx, offerID, peach.PerformInstantTradeBuyOfferRequest{
			PaymentMethod:         peachMethod,
			Currency:              currency,
			PaymentDataHashed:     bundle.PaymentDataHashed,
			PaymentDataEncrypted:  bundle.PaymentDataEncrypted,
			PaymentDataSignature:  bundle.PaymentDataSignature,
			SymmetricKeyEncrypted: bundle.SymmetricKeyEncrypted,
			SymmetricKeySignature: bundle.SymmetricKeySignature,
			EscrowVersion:         peach.EscrowVersionV4,
		})
		if err != nil {
			return nil, fmt.Errorf("peach: instant trade buy offer %s: %w", offerID, err)
		}
		return t.finalizePeachEscrowV4(ctx, client, terms, contract)
	}

	// Non-instant trade: submit a signed Buy Offer trade request. ResolveDeposit
	// will poll hasTurnedToMyContract until the buyer accepts and then submit
	// Escrow V4 seller data to obtain the deposit address.
	encDetails, detailsSig, err := client.Identity().CreateBuyOfferTradeDetails(
		peach.BuyOfferTradeDetails{
			Buyer:         buyerUser.ID,
			Seller:        selfUser.ID,
			OfferID:       buyOfferID,
			PaymentMethod: peachMethod,
			Amount:        strconv.FormatInt(buyOffer.AmountSats, 10),
			Price:         in.FiatAmount,
			Premium:       buyOffer.Premium,
			Currency:      currency,
		},
		*buyerUser,
		selfUser.PublicUser,
	)
	if err != nil {
		return nil, fmt.Errorf("peach: encrypt trade details: %w", err)
	}
	reqResp, err := client.PerformBuyOfferTradeRequest(ctx, offerID, peach.PerformBuyOfferTradeRequest{
		PaymentMethod:                        peachMethod,
		Currency:                             currency,
		PaymentDataHashed:                    bundle.PaymentDataHashed,
		PaymentDataEncrypted:                 bundle.PaymentDataEncrypted,
		PaymentDataSignature:                 bundle.PaymentDataSignature,
		SymmetricKeyEncrypted:                bundle.SymmetricKeyEncrypted,
		SymmetricKeySignature:                bundle.SymmetricKeySignature,
		EscrowVersion:                        peach.EscrowVersionV4,
		EncryptedTradeDetails:                encDetails,
		EncryptedTradeDetailsSellerSignature: detailsSig,
	})
	if err != nil {
		return nil, fmt.Errorf("peach: perform trade request for buy offer %s: %w", offerID, err)
	}
	return &TakeResult{
		Execution: map[string]any{
			"exchange":         "peachbitcoin",
			"offer_id":         offerID,
			"buy_offer_id":     buyOfferID,
			"trade_request_id": reqResp.ID,
			"payment_method":   peachMethod,
			"currency":         currency,
			"amount_sat":       buyOffer.AmountSats,
			"fiat_amount":      in.FiatAmount,
			"peach_sale":       terms,
			"escrow_version":   peach.EscrowVersionV4,
			"instant_trade":    false,
		},
	}, nil
}

// peachSale survives the asynchronous buyer acceptance and any restart.
type peachSale struct {
	Offer                           int64
	Buyer, Seller, Method, Currency string
	Amount                          int64
	Minimum                         float64
}

// peachSaleFrom reads the terms of the sale that the operator approved.
func peachSaleFrom(execution map[string]any) (peachSale, error) {
	var sale peachSale
	raw, err := json.Marshal(execution["peach_sale"])
	if err != nil || json.Unmarshal(raw, &sale) != nil || sale.Offer <= 0 {
		return peachSale{}, fmt.Errorf("peach: missing original sale terms")
	}
	return sale, nil
}

// matchesFunded reports whether a contract that waits for its release still has
// the approved terms and the escrow that this trade funded.
func (sale peachSale) matchesFunded(c *peach.Contract, escrowAddress string) error {
	switch {
	case sale.Seller == "" || c.Seller.ID != sale.Seller || sale.Buyer == "" || c.Buyer.ID != sale.Buyer:
		return fmt.Errorf("peach: contract parties changed")
	case c.BuyOffer69ID != nil && *c.BuyOffer69ID != sale.Offer:
		return fmt.Errorf("peach: contract belongs to another offer")
	case sale.Amount <= 0 || c.Amount != sale.Amount:
		return fmt.Errorf("peach: contract amount %d sats differs from the approved %d sats", c.Amount, sale.Amount)
	case sale.Currency == "" || !strings.EqualFold(c.Currency, sale.Currency) || sale.Method == "" || c.PaymentMethod != sale.Method:
		return fmt.Errorf("peach: contract payment terms changed")
	case !(sale.Minimum > 0 && c.Price >= sale.Minimum) || math.IsInf(c.Price, 0):
		return fmt.Errorf("peach: contract price %.2f is below the approved %.2f %s", c.Price, sale.Minimum, sale.Currency)
	case escrowAddress == "" || c.Escrow != escrowAddress:
		return fmt.Errorf("peach: contract escrow differs from the one this trade funded")
	}
	return nil
}

func (sale peachSale) validate(c *peach.Contract, contractID string) error {
	if c == nil || contractID == "" || c.ID != contractID || c.BuyOffer69ID == nil || *c.BuyOffer69ID != sale.Offer ||
		sale.Offer <= 0 || sale.Seller == "" || sale.Buyer == "" || c.Seller.ID != sale.Seller || c.Buyer.ID != sale.Buyer ||
		sale.Amount <= 0 || c.Amount != sale.Amount || sale.Currency == "" || !strings.EqualFold(c.Currency, sale.Currency) ||
		sale.Method == "" || c.PaymentMethod != sale.Method || !(sale.Minimum > 0 && c.Price >= sale.Minimum) || math.IsInf(c.Price, 0) ||
		c.EscrowVersion != peach.EscrowVersionV4 || c.EscrowV4 == nil || c.TradeStatus != "fundEscrow" {
		return fmt.Errorf("peach: contract does not match the confirmed sale or is not ready to fund")
	}
	return nil
}

func (t *Taker) finalizePeachEscrowV4(ctx context.Context, client *peach.Client, sale peachSale, contract *peach.Contract) (*TakeResult, error) {
	if contract == nil || strings.TrimSpace(contract.ID) == "" {
		return nil, fmt.Errorf("peach: missing contract")
	}
	id := contract.ID
	if contract.EscrowV4 == nil || strings.TrimSpace(contract.EscrowV4.PeachFeeAddress) == "" {
		fresh, err := client.GetContract(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("peach: reload contract %s: %w", id, err)
		}
		contract = fresh
	}
	if err := sale.validate(contract, id); err != nil {
		return nil, err
	}
	if client.Identity() == nil || client.Identity().UserID() != sale.Seller {
		return nil, fmt.Errorf("peach: seller identity changed")
	}
	if !contract.EscrowV4.SellerDataSubmitted {
		if t.peachReturnAddr == nil {
			return nil, fmt.Errorf("peach: return address unavailable")
		}
		returnAddr, err := t.peachReturnAddr(ctx)
		if err != nil {
			return nil, fmt.Errorf("peach: resolve return address: %w", err)
		}
		peachPGP, err := client.PeachPGPPublicKey(ctx)
		if err != nil {
			return nil, fmt.Errorf("peach: fetch Peach PGP public key: %w", err)
		}
		fees, err := client.GetFeeEstimate(ctx)
		if err != nil {
			return nil, fmt.Errorf("peach: fetch fee estimate: %w", err)
		}
		releaseFeeRate := peach.ComputeReleaseFeeRate(contract.Amount, fees.HalfHourFee)
		sellerData, _, err := client.Identity().CreateEscrowV4SellerData(contract, returnAddr, releaseFeeRate, peachPGP)
		if err != nil {
			return nil, fmt.Errorf("peach: build escrow v4 seller data: %w", err)
		}
		if _, err = client.PostEscrowV4SellerData(ctx, id, *sellerData); err != nil {
			return nil, fmt.Errorf("peach: submit seller data: %w", err)
		}
		contract, err = client.GetContract(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("peach: reload escrow: %w", err)
		}
		if err = sale.validate(contract, id); err != nil {
			return nil, err
		}
		if contract.EscrowV4.ReturnAddress != returnAddr {
			return nil, fmt.Errorf("peach: return address changed")
		}
	}
	if !contract.EscrowV4.SellerDataSubmitted || strings.TrimSpace(contract.EscrowV4.ReturnAddress) == "" {
		return nil, fmt.Errorf("peach: incomplete seller data")
	}
	sellerKey, leafKey, err := client.Identity().OwnEscrowV4Keys(contract, "seller")
	if err != nil {
		return nil, err
	}
	if _, _, err = peach.VerifyEscrowV4(contract, "seller", sellerKey.PubKey(), leafKey.PubKey(), client.Identity().Network()); err != nil {
		return nil, fmt.Errorf("peach: refuse to fund unverified escrow for contract %s: %w", id, err)
	}
	return &TakeResult{DepositAddress: contract.Escrow, Execution: map[string]any{
		"exchange": "peachbitcoin", "offer_id": strconv.FormatInt(sale.Offer, 10), "buy_offer_id": sale.Offer,
		"contract_id": id, "escrow_address": contract.Escrow, "escrow_version": contract.EscrowVersion,
		"amount_sat": contract.Amount, "fiat_amount": contract.Price, "currency": sale.Currency,
		"payment_method": sale.Method, "return_address": contract.EscrowV4.ReturnAddress, "instant_trade": true, "peach_sale": sale,
	}}, nil
}

func (t *Taker) pollPeachDeposit(ctx context.Context, execution map[string]any) (string, string, error) {
	client, err := t.peachClient(ctx)
	if err != nil {
		return "", "", err
	}
	offerID := strings.TrimPrefix(StringField(execution, "offer_id"), offerprice.PeachBidPrefix)
	if offerID == "" {
		return "", "", fmt.Errorf("peach: offer_id missing from execution")
	}
	buyOfferID, err := peach.ParseNumericOfferID(offerID)
	if err != nil {
		return "", "", err
	}
	sale, err := peachSaleFrom(execution)
	if err != nil {
		return "", "", err
	}
	if sale.Offer != buyOfferID {
		return "", "", fmt.Errorf("peach: missing original sale terms")
	}
	if id := StringField(execution, "contract_id"); id != "" {
		c, err := client.GetContract(ctx, id)
		if err != nil {
			return "", "", err
		}
		if err = sale.validate(c, id); err != nil {
			return "", "", err
		}
		res, err := t.finalizePeachEscrowV4(ctx, client, sale, c)
		if err != nil {
			return "", "", err
		}
		if previous := StringField(execution, "escrow_address"); previous != "" && previous != res.DepositAddress {
			return "", "", fmt.Errorf("peach: escrow changed")
		}
		for k, v := range res.Execution {
			execution[k] = v
		}
		return res.DepositAddress, "", nil
	}

	deadline := time.Now().Add(depositPollTimeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		turned, err := client.HasBuyOfferTurnedToMyContract(ctx, offerID)
		if err != nil {
			return "", "", fmt.Errorf("peach: poll trade request status: %w", err)
		}
		if turned != nil && turned.Success && turned.Contract != nil {
			res, err := t.finalizePeachEscrowV4(ctx, client, sale, turned.Contract)
			if err != nil {
				return "", "", err
			}
			for k, v := range res.Execution {
				execution[k] = v
			}
			return res.DepositAddress, "", nil
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(depositPollInterval):
		}
	}
	_ = client.RemovePerformedBuyOfferTradeRequest(context.WithoutCancel(ctx), offerID)
	return "", "", fmt.Errorf("peach: buyer did not accept trade request for offer %s within %s", offerID, depositPollTimeout)
}

// ---------- Releaser ----------

func (r *Releaser) peachClient(ctx context.Context) (*peach.Client, error) {
	if r == nil {
		return nil, fmt.Errorf("peach client is not configured")
	}
	if r.peachFactory != nil {
		return r.peachFactory(ctx)
	}
	if r.peach != nil {
		return r.peach, nil
	}
	return nil, fmt.Errorf("peach client is not configured")
}

func (r *Releaser) reconcilePeachRelease(ctx context.Context, contractID string) (*ReleaseResult, error) {
	client, err := r.peachClient(ctx)
	if err != nil || client == nil {
		return nil, fmt.Errorf("no verified payout for peachbitcoin contract %s", contractID)
	}
	contract, err := client.GetContract(ctx, contractID)
	if err != nil {
		return nil, err
	}
	if contract != nil && contract.ID == contractID && strings.TrimSpace(contract.ReleaseTxID) != "" &&
		(contract.PaymentConfirmed != nil || contract.TradeStatus == "tradeCompleted" || contract.TradeStatus == "rateUser" || contract.TradeStatus == "payoutPending") {
		return &ReleaseResult{
			ReleaseTxID: strings.TrimSpace(contract.ReleaseTxID),
			Raw: map[string]any{
				"exchange":     "peachbitcoin",
				"contract_id":  contractID,
				"trade_status": contract.TradeStatus,
			},
		}, nil
	}
	return nil, fmt.Errorf("no verified payout for peachbitcoin contract %s", contractID)
}

func (r *Releaser) releasePeach(ctx context.Context, contractID string, execution map[string]any) (*ReleaseResult, error) {
	client, partialSigHex, released, err := r.signPeachRelease(ctx, contractID, execution)
	if err != nil {
		return nil, releaseerr.MarkNotSent(err)
	}
	if released != nil {
		return released, nil
	}
	resp, err := client.ConfirmPaymentSeller(ctx, contractID, peach.ConfirmPaymentSellerRequest{
		MusigPartialSignature: partialSigHex,
	})
	if err != nil {
		return nil, fmt.Errorf("peach: confirm payment seller for %s: %w", contractID, err)
	}

	releaseTxID := ""
	if resp != nil {
		releaseTxID = strings.TrimSpace(resp.TxID)
	}
	if releaseTxID == "" {
		if refreshed, rErr := client.GetContract(ctx, contractID); rErr == nil && refreshed != nil {
			releaseTxID = strings.TrimSpace(refreshed.ReleaseTxID)
		}
	}
	return &ReleaseResult{
		ReleaseTxID: releaseTxID,
		Verified:    releaseTxID != "" || (resp != nil && resp.Success),
		Raw: map[string]any{
			"exchange":    "peachbitcoin",
			"contract_id": contractID,
			"tx_id":       releaseTxID,
		},
	}, nil
}

// signPeachRelease checks the contract against our record of the trade and signs the
// Escrow V4 release. It confirms nothing. An already released contract returns its
// payout instead.
func (r *Releaser) signPeachRelease(ctx context.Context, contractID string, execution map[string]any) (*peach.Client, string, *ReleaseResult, error) {
	client, err := r.peachClient(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	if client == nil || client.Identity() == nil {
		return nil, "", nil, fmt.Errorf("peach client is not configured")
	}
	contract, err := client.GetContract(ctx, contractID)
	if err != nil {
		return nil, "", nil, fmt.Errorf("peach: get contract %s: %w", contractID, err)
	}
	if contract == nil || contract.ID != contractID {
		return nil, "", nil, releaseerr.Refusef("peach: contract identity mismatch for %s", contractID)
	}
	if !strings.EqualFold(contract.Seller.ID, client.UserID()) {
		return nil, "", nil, releaseerr.Refusef("peach: refusing release for contract %s: we are not the seller", contractID)
	}
	if contract.DisputeActive || strings.EqualFold(contract.TradeStatus, "dispute") {
		return nil, "", nil, releaseerr.Refusef("peach: refusing release for disputed contract %s", contractID)
	}
	if contract.Canceled || strings.EqualFold(contract.TradeStatus, "tradeCanceled") {
		return nil, "", nil, releaseerr.Refusef("peach: refusing release for canceled contract %s", contractID)
	}
	// Already released -> idempotent return.
	if strings.TrimSpace(contract.ReleaseTxID) != "" && contract.PaymentConfirmed != nil {
		return client, "", &ReleaseResult{
			ReleaseTxID: strings.TrimSpace(contract.ReleaseTxID),
			Raw: map[string]any{
				"exchange":     "peachbitcoin",
				"contract_id":  contractID,
				"trade_status": contract.TradeStatus,
			},
		}, nil
	}

	sale, err := peachSaleFrom(execution)
	if err != nil {
		return nil, "", nil, releaseerr.Refusef("%w", err)
	}
	if err := sale.matchesFunded(contract, StringField(execution, "escrow_address")); err != nil {
		return nil, "", nil, releaseerr.Refusef("refusing release for contract %s: %w", contractID, err)
	}

	if err := peach.VerifyBuyerReleaseAddress(contract); err != nil {
		return nil, "", nil, releaseerr.Refusef("%w", err)
	}
	if err := client.Identity().VerifyContractTradeDetails(contract); err != nil {
		return nil, "", nil, releaseerr.Refusef("%w", err)
	}

	if contract.EscrowVersion != peach.EscrowVersionV4 {
		return nil, "", nil, releaseerr.Refusef("peach: unsupported escrow version %d on contract %s (expected escrow v4)", contract.EscrowVersion, contractID)
	}
	if contract.EscrowV4 == nil || !contract.EscrowV4.BuyerHasSigned || contract.EscrowV4.Release == nil {
		return nil, "", nil, fmt.Errorf("%w (contract %s status=%s)", ErrPeachAwaitingBuyerPaymentMade, contractID, contract.TradeStatus)
	}

	sellOfferID := peach.SellOfferIDFromContract(contractID)
	fundingResp, err := client.GetFundingStatus(ctx, sellOfferID)
	if err != nil {
		return nil, "", nil, fmt.Errorf("peach: get funding status for %s: %w", sellOfferID, err)
	}
	if fundingResp == nil || len(fundingResp.Funding.TxIDs) == 0 {
		return nil, "", nil, fmt.Errorf("peach: funding status missing for contract %s", contractID)
	}

	var rawFundingTxHex string
	if r.rawTxFetcher == nil {
		return nil, "", nil, fmt.Errorf("peach: no Bitcoin transaction source is configured to verify the escrow")
	}
	// With several funding transactions the signer refuses the release.
	if len(fundingResp.Funding.TxIDs) == 1 {
		rawFundingTxHex, err = r.rawTxFetcher.FetchTransactionHex(ctx, fundingResp.Funding.TxIDs[0])
		if err != nil {
			return nil, "", nil, fmt.Errorf("peach: fetch funding tx %s to verify escrow output: %w", fundingResp.Funding.TxIDs[0], err)
		}
	}

	partialSigHex, err := client.Identity().CreateEscrowV4SellerSignature(
		contract,
		fundingResp.Funding,
		rawFundingTxHex,
		client.NonceGuard(),
	)
	if errors.Is(err, peach.ErrNonceClaimUnavailable) {
		// Nothing was signed. The same session can be claimed on a later try.
		return nil, "", nil, fmt.Errorf("peach: sign escrow v4 release for %s: %w", contractID, err)
	}
	if err != nil {
		return nil, "", nil, releaseerr.Refusef("peach: sign escrow v4 release for %s: %w", contractID, err)
	}
	return client, partialSigHex, nil, nil
}

// ---------- Counterparty Payment Details & Encrypted Chat ----------

func (p *PaymentResolver) peachClient(ctx context.Context) (*peach.Client, error) {
	if p == nil {
		return nil, fmt.Errorf("peach client is not configured")
	}
	if p.peachFactory != nil {
		return p.peachFactory(ctx)
	}
	if p.peach != nil {
		return p.peach, nil
	}
	return nil, fmt.Errorf("peach client is not configured")
}

func (p *PaymentResolver) fetchPeach(ctx context.Context, exchange string, execution map[string]any) (json.RawMessage, error) {
	client, err := p.peachClient(ctx)
	if err != nil {
		return nil, err
	}
	contractID := StringField(execution, "contract_id")
	if contractID == "" {
		return nil, fmt.Errorf("peach: contract_id missing from execution")
	}
	contract, err := client.GetContract(ctx, contractID)
	if err != nil {
		return nil, err
	}
	raw, err := client.DecryptCounterpartyPaymentData(contract)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(counterpartyEnvelope{
		Exchange:  exchange,
		Source:    "structured",
		FetchedAt: time.Now().UTC(),
		Raw:       raw,
	})
	if err != nil {
		return nil, fmt.Errorf("dexaccount: marshal peach counterparty payment envelope: %w", err)
	}
	return out, nil
}

type peachChat struct {
	resolve func(ctx context.Context) (*peach.Client, error)
}

func (c peachChat) SendMessage(ctx context.Context, orderID, text string) error {
	client, err := c.resolve(ctx)
	if err != nil {
		return err
	}
	return client.SendDecryptedChatMessage(ctx, orderID, text)
}

func (c peachChat) Messages(ctx context.Context, orderID string) ([]TradeChatMessage, error) {
	client, err := c.resolve(ctx)
	if err != nil {
		return nil, err
	}
	msgs, err := client.GetDecryptedChatMessages(ctx, orderID)
	if err != nil {
		return nil, err
	}
	out := make([]TradeChatMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, TradeChatMessage{
			Time:     m.Time,
			Sender:   m.From,
			Text:     m.Text,
			Outbound: m.Outbound,
		})
	}
	return out, nil
}

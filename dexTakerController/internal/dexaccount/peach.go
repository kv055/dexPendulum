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

	"commons/peach"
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
// canonical payment method name.
type PeachPayoutInfoLoader interface {
	GetPeachAccountPayoutInfo(ctx context.Context, paymentMethodName string) (*peach.AccountPayoutInfo, error)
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

	offerID := strings.TrimSpace(in.OfferID)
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
	if wantSats := BTCToSats(in.BTCAmount); wantSats > 0 && buyOffer.AmountSats != wantSats {
		return nil, fmt.Errorf("peach: buy offer %s amount %d sats does not match confirmed %d sats", offerID, buyOffer.AmountSats, wantSats)
	}
	peachMethod, err := peach.MatchOfferPaymentMethod(paymentMethod, currency, buyOffer.MeansOfPayment)
	if err != nil {
		return nil, err
	}

	acctInfo, err := loader.GetPeachAccountPayoutInfo(ctx, paymentMethod)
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
		return t.finalizePeachEscrowV4(ctx, client, offerID, buyOfferID, peachMethod, currency, contract)
	}

	// Non-instant trade: submit a signed Buy Offer trade request. ResolveDeposit
	// will poll hasTurnedToMyContract until the buyer accepts and then submit
	// Escrow V4 seller data to obtain the deposit address.
	fiatPrice := in.FiatAmount
	if fiatPrice <= 0 {
		prices, priceErr := client.GetMarketPrices(ctx)
		if priceErr != nil {
			return nil, fmt.Errorf("peach: fetch market prices for trade request: %w", priceErr)
		}
		spot := prices[currency]
		if spot <= 0 {
			return nil, fmt.Errorf("peach: market price unavailable for %s", currency)
		}
		fiatPrice = math.Round((float64(buyOffer.AmountSats)/1e8)*spot*(1+buyOffer.Premium/100)*100) / 100
	}
	encDetails, detailsSig, err := client.Identity().CreateBuyOfferTradeDetails(
		peach.BuyOfferTradeDetails{
			Buyer:         buyerUser.ID,
			Seller:        selfUser.ID,
			OfferID:       buyOfferID,
			PaymentMethod: peachMethod,
			Amount:        strconv.FormatInt(buyOffer.AmountSats, 10),
			Price:         fiatPrice,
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
			"fiat_amount":      reqResp.Price,
			"escrow_version":   peach.EscrowVersionV4,
			"instant_trade":    false,
		},
	}, nil
}

func (t *Taker) finalizePeachEscrowV4(
	ctx context.Context,
	client *peach.Client,
	offerID string,
	buyOfferID int64,
	peachMethod, currency string,
	contract *peach.Contract,
) (*TakeResult, error) {
	if contract == nil || strings.TrimSpace(contract.ID) == "" {
		return nil, fmt.Errorf("peach: missing contract after taking buy offer %s", offerID)
	}
	// Ensure we have full contract fields (escrowV4.peachFeeAddress, buyerPublicKey, etc.).
	if contract.EscrowV4 == nil || strings.TrimSpace(contract.EscrowV4.PeachFeeAddress) == "" {
		fresh, err := client.GetContract(ctx, contract.ID)
		if err != nil {
			return nil, fmt.Errorf("peach: reload contract %s: %w", contract.ID, err)
		}
		contract = fresh
	}
	if contract.BuyOffer69ID == nil {
		idCopy := buyOfferID
		contract.BuyOffer69ID = &idCopy
	}

	escrowAddr := strings.TrimSpace(contract.Escrow)
	returnAddr := ""
	if contract.EscrowV4 != nil {
		returnAddr = strings.TrimSpace(contract.EscrowV4.ReturnAddress)
	}

	if contract.EscrowVersion == peach.EscrowVersionV4 && (contract.EscrowV4 == nil || !contract.EscrowV4.SellerDataSubmitted || escrowAddr == "") {
		var err error
		returnAddr, err = t.peachReturnAddr(ctx)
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
		resp, err := client.PostEscrowV4SellerData(ctx, contract.ID, *sellerData)
		if err != nil {
			return nil, fmt.Errorf("peach: submit escrow v4 seller data for contract %s: %w", contract.ID, err)
		}
		escrowAddr = strings.TrimSpace(resp.Escrow)
		// Re-fetch contract and cryptographically verify the returned Taproot escrow
		// address against our locally reconstructed MuSig2 + dispute-leaf output.
		verified, err := client.GetContract(ctx, contract.ID)
		if err != nil {
			return nil, fmt.Errorf("peach: reload contract %s to verify escrow: %w", contract.ID, err)
		}
		contract = verified
		if contract.BuyOffer69ID == nil {
			idCopy := buyOfferID
			contract.BuyOffer69ID = &idCopy
		}
		sellerKey, leafKey, err := client.Identity().OwnEscrowV4Keys(contract, "seller")
		if err != nil {
			return nil, err
		}
		if _, _, err := peach.VerifyEscrowV4(contract, "seller", sellerKey.PubKey(), leafKey.PubKey(), client.Identity().Network()); err != nil {
			return nil, fmt.Errorf("peach: refuse to fund unverified escrow for contract %s: %w", contract.ID, err)
		}
		escrowAddr = strings.TrimSpace(contract.Escrow)
	}
	if !LooksLikeOnChainAddress(escrowAddr) {
		return nil, fmt.Errorf("peach: invalid escrow address %q for contract %s", escrowAddr, contract.ID)
	}

	return &TakeResult{
		DepositAddress: escrowAddr,
		Execution: map[string]any{
			"exchange":       "peachbitcoin",
			"offer_id":       offerID,
			"buy_offer_id":   buyOfferID,
			"contract_id":    contract.ID,
			"escrow_address": escrowAddr,
			"escrow_version": contract.EscrowVersion,
			"amount_sat":     contract.Amount,
			"fiat_amount":    contract.Price,
			"currency":       currency,
			"payment_method": peachMethod,
			"return_address": returnAddr,
			"instant_trade":  true,
		},
	}, nil
}

func (t *Taker) pollPeachDeposit(ctx context.Context, execution map[string]any) (string, string, error) {
	client, err := t.peachClient(ctx)
	if err != nil {
		return "", "", err
	}
	offerID := StringField(execution, "offer_id")
	if offerID == "" {
		return "", "", fmt.Errorf("peach: offer_id missing from execution")
	}
	buyOfferID, err := peach.ParseNumericOfferID(offerID)
	if err != nil {
		return "", "", err
	}
	peachMethod := StringField(execution, "payment_method")
	currency := StringField(execution, "currency")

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
			res, err := t.finalizePeachEscrowV4(ctx, client, offerID, buyOfferID, peachMethod, currency, turned.Contract)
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

func (r *Releaser) releasePeach(ctx context.Context, contractID string) (*ReleaseResult, error) {
	client, err := r.peachClient(ctx)
	if err != nil {
		return nil, err
	}
	if client == nil || client.Identity() == nil {
		return nil, fmt.Errorf("peach client is not configured")
	}
	contract, err := client.GetContract(ctx, contractID)
	if err != nil {
		return nil, fmt.Errorf("peach: get contract %s: %w", contractID, err)
	}
	if contract == nil || contract.ID != contractID {
		return nil, fmt.Errorf("peach: contract identity mismatch for %s", contractID)
	}
	if !strings.EqualFold(contract.Seller.ID, client.UserID()) {
		return nil, fmt.Errorf("peach: refusing release for contract %s: we are not the seller", contractID)
	}
	if contract.DisputeActive || strings.EqualFold(contract.TradeStatus, "dispute") {
		return nil, fmt.Errorf("peach: refusing release for disputed contract %s", contractID)
	}
	if contract.Canceled || strings.EqualFold(contract.TradeStatus, "tradeCanceled") {
		return nil, fmt.Errorf("peach: refusing release for canceled contract %s", contractID)
	}
	// Already released -> idempotent return.
	if strings.TrimSpace(contract.ReleaseTxID) != "" && contract.PaymentConfirmed != nil {
		return &ReleaseResult{
			ReleaseTxID: strings.TrimSpace(contract.ReleaseTxID),
			Raw: map[string]any{
				"exchange":     "peachbitcoin",
				"contract_id":  contractID,
				"trade_status": contract.TradeStatus,
			},
		}, nil
	}

	if err := peach.VerifyBuyerReleaseAddress(contract); err != nil {
		return nil, err
	}
	if err := client.Identity().VerifyContractTradeDetails(contract); err != nil {
		return nil, err
	}

	if contract.EscrowVersion != peach.EscrowVersionV4 {
		return nil, fmt.Errorf("peach: unsupported escrow version %d on contract %s (expected escrow v4)", contract.EscrowVersion, contractID)
	}
	if contract.EscrowV4 == nil || !contract.EscrowV4.BuyerHasSigned || contract.EscrowV4.Release == nil {
		return nil, fmt.Errorf("%w (contract %s status=%s)", ErrPeachAwaitingBuyerPaymentMade, contractID, contract.TradeStatus)
	}

	sellOfferID := peach.SellOfferIDFromContract(contractID)
	fundingResp, err := client.GetFundingStatus(ctx, sellOfferID)
	if err != nil {
		return nil, fmt.Errorf("peach: get funding status for %s: %w", sellOfferID, err)
	}
	if fundingResp == nil || len(fundingResp.Funding.TxIDs) == 0 {
		return nil, fmt.Errorf("peach: funding status missing for contract %s", contractID)
	}

	var rawFundingTxHex string
	if r.rawTxFetcher != nil && len(fundingResp.Funding.TxIDs) == 1 {
		rawFundingTxHex, err = r.rawTxFetcher.FetchTransactionHex(ctx, fundingResp.Funding.TxIDs[0])
		if err != nil {
			return nil, fmt.Errorf("peach: fetch funding tx %s to verify escrow output: %w", fundingResp.Funding.TxIDs[0], err)
		}
	}

	partialSigHex, err := client.Identity().CreateEscrowV4SellerSignature(
		contract,
		fundingResp.Funding,
		rawFundingTxHex,
		client.NonceGuard(),
	)
	if err != nil {
		return nil, fmt.Errorf("peach: sign escrow v4 release for %s: %w", contractID, err)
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

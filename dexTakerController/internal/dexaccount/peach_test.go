package dexaccount

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"commons/peach"
	"dexTakerController/internal/releaseerr"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"golang.org/x/crypto/ripemd160"
)

const (
	peachTestSellerMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	peachTestBuyerMnemonic  = "zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo wrong"
	peachTestServerMnemonic = "legal winner thank year wave sausage worth useful legal winner thank yellow"
)

type fakePeachPayoutLoader struct {
	info *peach.AccountPayoutInfo
}

func (f fakePeachPayoutLoader) GetPeachAccountPayoutInfo(context.Context, string, string) (*peach.AccountPayoutInfo, error) {
	return f.info, nil
}

type fakeRawTxFetcher struct {
	hexByTxID map[string]string
}

func (f fakeRawTxFetcher) FetchTransactionHex(_ context.Context, txid string) (string, error) {
	return f.hexByTxID[txid], nil
}

// fakePeachNonceGuard counts successful claims.
type fakePeachNonceGuard struct {
	err    error
	claims int
}

func (g *fakePeachNonceGuard) ClaimNonceSession(peach.NonceSession) error {
	if g.err == nil {
		g.claims++
	}
	return g.err
}

func testPeachIdentity(t *testing.T, mnemonic string) *peach.Identity {
	t.Helper()
	id, err := peach.NewIdentityFromMnemonic(mnemonic, peach.IdentityOptions{Network: peach.NetworkRegtest})
	if err != nil {
		t.Fatalf("NewIdentityFromMnemonic: %v", err)
	}
	return id
}

func testPeachPublicUser(id *peach.Identity) peach.PublicUser {
	pub := id.PGPPublicKey()
	proof := id.SignPeachUserMessage(pub)
	return peach.PublicUser{
		ID:                id.UserID(),
		PGPPublicKey:      pub,
		PGPPublicKeyProof: proof,
		PGPPublicKeys:     []peach.PGPPublicKeyProof{{PublicKey: pub, Proof: proof}},
	}
}

func testRegtestTaprootAddr(t *testing.T) string {
	t.Helper()
	k, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	a, err := btcutil.NewAddressTaproot(schnorr.SerializePubKey(txscript.ComputeTaprootKeyNoScript(k.PubKey())), peach.NetworkRegtest.ChainParams())
	if err != nil {
		t.Fatal(err)
	}
	return a.EncodeAddress()
}

func testHash160Hex(b []byte) string {
	s := sha256.Sum256(b)
	r := ripemd160.New()
	_, _ = r.Write(s[:])
	return hex.EncodeToString(r.Sum(nil))
}

func TestPeachTakeReleaseChatAndCounterpartyLifecycle(t *testing.T) {
	seller := testPeachIdentity(t, peachTestSellerMnemonic)
	buyer := testPeachIdentity(t, peachTestBuyerMnemonic)
	peachSrv := testPeachIdentity(t, peachTestServerMnemonic)

	buyOfferID := int64(5555)
	contractID := "901-5555"
	buyerKey, err := buyer.BuyOfferWalletKey(buyOfferID)
	if err != nil {
		t.Fatal(err)
	}
	buyerSecretHash := testHash160Hex(bytes.Repeat([]byte{0x11}, 20))
	peachFeeAddr := testRegtestTaprootAddr(t)
	returnAddr := testRegtestTaprootAddr(t)
	buyerReleaseAddr := testRegtestTaprootAddr(t)

	var (
		contract         *peach.Contract
		funding          peach.FundingStatus
		fundingTxHex     string
		confirmedPartial string
		chatMessages     []peach.ChatMessage
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/user/auth/":
			_ = json.NewEncoder(w).Encode(peach.AuthResponse{AccessToken: "tok", Expiry: 9999999999999})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/user/me":
			_ = json.NewEncoder(w).Encode(peach.SelfUser{PublicUser: testPeachPublicUser(seller)})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/user/"+buyer.UserID():
			_ = json.NewEncoder(w).Encode(testPeachPublicUser(buyer))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/info":
			var info peach.InfoResponse
			info.Peach.PGPPublicKey = peachSrv.PGPPublicKey()
			info.Fees.Escrow = 0.02
			_ = json.NewEncoder(w).Encode(info)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/estimateFees":
			_ = json.NewEncoder(w).Encode(peach.FeeEstimate{HalfHourFee: 3.0})
		case r.Method == http.MethodGet && r.URL.Path == "/v069/buyOffer/5555":
			_ = json.NewEncoder(w).Encode(peach.BuyOffer69{
				ID:             buyOfferID,
				AmountSats:     100_000,
				UserID:         buyer.UserID(),
				Premium:        2.5,
				MeansOfPayment: map[string][]string{"EUR": {"instantSepa", "sepa"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v069/buyOffer/5555/canPerformInstantTrade":
			_, _ = w.Write([]byte(`{"result":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v069/buyOffer/5555/performInstantTrade":
			var req peach.PerformInstantTradeBuyOfferRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode instant trade: %v", err)
			}
			// Buyer decrypts symmetric key and attaches their own encrypted payment details.
			symKey, err := buyer.DecryptAsymmetric(req.SymmetricKeyEncrypted)
			if err != nil {
				t.Errorf("buyer decrypt symKey: %v", err)
			}
			buyerPDEnc, buyerPDSig, err := buyer.SignAndEncryptSymmetric(`{"iban":"FR7630006000011234567890189","beneficiary":"Bob Buyer"}`, symKey)
			if err != nil {
				t.Errorf("buyer encrypt payment data: %v", err)
			}
			contract = &peach.Contract{
				ID:                        contractID,
				Seller:                    testPeachPublicUser(seller),
				Buyer:                     testPeachPublicUser(buyer),
				SymmetricKeyEncrypted:     req.SymmetricKeyEncrypted,
				SymmetricKeySignature:     req.SymmetricKeySignature,
				Amount:                    100_000,
				Currency:                  req.Currency,
				Price:                     98.50,
				BuyerFee:                  0.02,
				PaymentMethod:             req.PaymentMethod,
				PaymentDataEncrypted:      req.PaymentDataEncrypted,
				PaymentDataSignature:      req.PaymentDataSignature,
				BuyerPaymentDataEncrypted: buyerPDEnc,
				BuyerPaymentDataSignature: buyerPDSig,
				EscrowVersion:             peach.EscrowVersionV4,
				BuyOffer69ID:              &buyOfferID,
				TradeStatus:               "fundEscrow",
				EscrowV4: &peach.EscrowV4ContractInfo{
					BuyerPublicKey:  hex.EncodeToString(buyerKey.PubKey().SerializeCompressed()),
					BuyerSecretHash: buyerSecretHash,
					PeachFeeAddress: peachFeeAddr,
				},
			}
			_ = json.NewEncoder(w).Encode(contract)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/contract/"+contractID+"/escrowV4/seller":
			var req peach.EscrowV4SellerData
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode escrowV4 seller data: %v", err)
			}
			secretHex, err := peachSrv.DecryptAsymmetric(req.EscrowSecretEncrypted)
			if err != nil {
				t.Errorf("server decrypt seller secret: %v", err)
			}
			secretBytes, _ := hex.DecodeString(secretHex)
			sellerSecretHash := testHash160Hex(secretBytes)
			out, err := peach.BuildEscrowV4(peach.EscrowV4Keys{
				BuyerPublicKey:      contract.EscrowV4.BuyerPublicKey,
				SellerPublicKey:     req.SellerPublicKey,
				SellerLeafPublicKey: req.SellerLeafPublicKey,
				BuyerSecretHash:     buyerSecretHash,
				SellerSecretHash:    sellerSecretHash,
			}, peach.NetworkRegtest)
			if err != nil {
				t.Errorf("BuildEscrowV4: %v", err)
			}
			contract.Escrow = out.Address
			contract.EscrowV4.SellerDataSubmitted = true
			contract.EscrowV4.SellerPublicKey = req.SellerPublicKey
			contract.EscrowV4.SellerLeafPublicKey = req.SellerLeafPublicKey
			contract.EscrowV4.SellerSecretHash = sellerSecretHash
			contract.EscrowV4.SellerPublicNonce = req.MusigPublicNonce
			contract.EscrowV4.ReturnAddress = req.ReturnAddress
			contract.EscrowV4.ReleaseFeeRate = req.ReleaseFeeRate
			contract.EscrowV4.SellerDataSignature = req.SellerDataSignature
			contract.EscrowV4.Release = nil
			// Stash sealed nonce for when buyer later marks payment made.
			contract.ReleaseTransaction = req.MusigSecretNonceSealed

			// Also build a real funding transaction paying contract.Amount to the escrow script.
			var prevHash chainhash.Hash
			ftx := wire.NewMsgTx(2)
			ftx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&prevHash, 0), nil, nil))
			ftx.AddTxOut(wire.NewTxOut(contract.Amount, out.OutputScript))
			fundingTxHex, _ = peach.SerializeTxHex(ftx)
			funding = peach.FundingStatus{
				Status:  "FUNDED",
				TxIDs:   []string{ftx.TxHash().String()},
				Vouts:   []uint32{0},
				Amounts: []int64{contract.Amount},
			}
			_ = json.NewEncoder(w).Encode(peach.EscrowV4SellerDataResponse{Escrow: out.Address})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/contract/"+contractID:
			_ = json.NewEncoder(w).Encode(contract)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/offer/901/escrow":
			_ = json.NewEncoder(w).Encode(peach.FundingStatusResponse{
				OfferID:       "901",
				Escrow:        contract.Escrow,
				ReturnAddress: returnAddr,
				Funding:       funding,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/contract/"+contractID+"/payment/confirm":
			var req peach.ConfirmPaymentSellerRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			confirmedPartial = req.MusigPartialSignature
			now := "2026-12-25T21:00:00Z"
			contract.PaymentConfirmed = &now
			contract.ReleaseTxID = "deadbeefrelease123"
			contract.TradeStatus = "tradeCompleted"
			_ = json.NewEncoder(w).Encode(peach.ConfirmPaymentSellerResponse{Success: true, TxID: contract.ReleaseTxID})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/contract/"+contractID+"/chat":
			var body struct {
				Message   string `json:"message"`
				Signature string `json:"signature"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			chatMessages = append(chatMessages, peach.ChatMessage{
				RoomID:    "contract-" + contractID,
				From:      seller.UserID(),
				Date:      "2026-12-25T20:30:00Z",
				Message:   body.Message,
				Signature: body.Signature,
			})
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/contract/"+contractID+"/chat":
			_ = json.NewEncoder(w).Encode(chatMessages)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	guard := &fakePeachNonceGuard{}
	client := peach.NewClient(seller, peach.ClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), NonceGuard: guard})

	// 1. Take Peach Buy Offer (instant trade -> Escrow V4 P2TR deposit address).
	taker := NewTaker(nil, nil, nil, nil, nil).
		WithPeach(client).
		WithPeachPayoutLoader(fakePeachPayoutLoader{
			info: &peach.AccountPayoutInfo{
				Provider:  "N26",
				OwnerName: "Ada Seller",
				BankDetails: map[string]string{
					"iban": "DE89370400440532013000",
					"bic":  "COBADEFFXXX",
				},
			},
		}).
		WithPeachReturnAddress(func(context.Context) (string, error) { return returnAddr, nil })

	res, err := taker.Take(context.Background(), OfferInput{
		Exchange:      "peachbitcoin",
		OfferID:       "bid:5555",
		FiatAmount:    98.50,
		BTCAmount:     0.001,
		FiatCurrency:  "EUR",
		PaymentMethod: "SEPA Instant",
	})
	if err != nil {
		t.Fatalf("Take(peachbitcoin): %v", err)
	}
	if !strings.HasPrefix(res.DepositAddress, "bcrt1p") {
		t.Fatalf("expected regtest taproot escrow address, got %q", res.DepositAddress)
	}
	if res.Execution["contract_id"] != contractID {
		t.Fatalf("contract_id = %v, want %s", res.Execution["contract_id"], contractID)
	}

	// A resumed take must re-check the live contract even with a cached address.
	saved, err := json.Marshal(res.Execution)
	if err != nil {
		t.Fatal(err)
	}
	var restored map[string]any
	if err = json.Unmarshal(saved, &restored); err != nil {
		t.Fatal(err)
	}
	restored["deposit_address"] = "stale"
	if addr, _, err := taker.ResolveDeposit(t.Context(), "peachbitcoin", restored); err != nil || addr != res.DepositAddress {
		t.Fatalf("resumed deposit: %q, %v", addr, err)
	}
	escrow := contract.Escrow
	contract.Escrow = "unverified"
	if addr, _, err := taker.ResolveDeposit(t.Context(), "peachbitcoin", restored); err == nil || addr != "" {
		t.Fatal("accepted a changed escrow on resume")
	}
	contract.Escrow = escrow

	// 2. PaymentResolver decrypts counterparty payment details and relays encrypted chat.
	resolver := NewPaymentResolver(nil, nil, nil, nil, nil).WithPeach(client)
	if !resolver.IsStructuredVenue("peachbitcoin") {
		t.Fatal("peachbitcoin should be classified as a structured payment venue")
	}
	cpRaw, err := resolver.FetchCounterparty(context.Background(), "peachbitcoin", res.Execution)
	if err != nil {
		t.Fatalf("FetchCounterparty: %v", err)
	}
	if !strings.Contains(string(cpRaw), "FR7630006000011234567890189") {
		t.Fatalf("counterparty envelope = %s", string(cpRaw))
	}
	chat, err := resolver.TradeChatFor(context.Background(), "peachbitcoin")
	if err != nil {
		t.Fatalf("TradeChatFor: %v", err)
	}
	if err := chat.SendMessage(context.Background(), contractID, "Hello from taker!"); err != nil {
		t.Fatalf("chat.SendMessage: %v", err)
	}
	msgs, err := chat.Messages(context.Background(), contractID)
	if err != nil || len(msgs) != 1 || msgs[0].Text != "Hello from taker!" {
		t.Fatalf("chat.Messages = (%+v, %v)", msgs, err)
	}

	// 3. Releaser refuses safely before buyer marks payment made (retryable error!).
	releaser := NewReleaser(nil, nil, nil, nil, HodlHodlEscrowConfig{}).
		WithPeach(client).
		WithRawTxFetcher(fakeRawTxFetcher{hexByTxID: map[string]string{funding.TxIDs[0]: fundingTxHex}})
	in := ReleaseInput{Exchange: "peachbitcoin", ContractID: contractID, Execution: restored}
	if _, err := releaser.Release(context.Background(), in); !errors.Is(err, ErrPeachAwaitingBuyerPaymentMade) {
		t.Fatalf("expected ErrPeachAwaitingBuyerPaymentMade before buyer signs, got %v", err)
	}

	// 4. Buyer marks payment made (creates Escrow V4 releaseTx + buyer MuSig2 partial sig).
	buyerRelease, err := buyer.CreateEscrowV4BuyerRelease(contract, funding, buyerReleaseAddr)
	if err != nil {
		t.Fatalf("CreateEscrowV4BuyerRelease: %v", err)
	}
	contract.ReleaseAddress = buyerReleaseAddr
	contract.EscrowV4.BuyerHasSigned = true
	contract.EscrowV4.Release = &peach.EscrowV4Release{
		ReleaseTx:                       buyerRelease.EscrowV4ReleaseTx,
		BuyerPublicNonce:                buyerRelease.MusigPublicNonce,
		ReleaseAddressContractSignature: buyerRelease.ReleaseAddressContractSignature,
		SellerPublicNonce:               contract.EscrowV4.SellerPublicNonce,
		SellerSecretNonceSealed:         contract.ReleaseTransaction,
	}

	// A contract that no longer matches the approved, funded sale needs an operator.
	unchanged := *contract
	for name, change := range map[string]func(){
		"escrow":   func() { contract.Escrow = "elsewhere" },
		"amount":   func() { contract.Amount++ },
		"price":    func() { contract.Price = 50 },
		"currency": func() { contract.Currency = "CHF" },
		"method":   func() { contract.PaymentMethod = "other" },
		"buyer":    func() { contract.Buyer.ID = "someone else" },
	} {
		change()
		_, err := releaser.Release(context.Background(), in)
		*contract = unchanged
		if !errors.Is(err, releaseerr.Refused) || !errors.Is(err, releaseerr.NotSent) {
			t.Fatalf("changed %s: err=%v, want Refused", name, err)
		}
	}
	if _, err := releaser.Release(context.Background(), ReleaseInput{Exchange: "peachbitcoin", ContractID: contractID}); !errors.Is(err, releaseerr.Refused) {
		t.Fatalf("no record of the sale: err=%v, want Refused", err)
	}
	// Without a claim nothing may be signed, but the next attempt can succeed.
	guard.err = peach.ErrNonceClaimUnavailable
	if _, err := releaser.Release(context.Background(), in); !errors.Is(err, releaseerr.NotSent) || errors.Is(err, releaseerr.Refused) {
		t.Fatalf("nonce store down: err=%v, want NotSent without a refusal", err)
	}
	guard.err = nil
	if confirmedPartial != "" || guard.claims != 0 {
		t.Fatalf("confirmed %q with %d claims before the release was allowed", confirmedPartial, guard.claims)
	}

	// 5. Releaser signs seller MuSig2 partial sig and submits ConfirmPaymentSeller!
	relRes, err := releaser.Release(context.Background(), in)
	if err != nil {
		t.Fatalf("Release(peachbitcoin): %v", err)
	}
	if guard.claims != 1 {
		t.Fatalf("nonce claims = %d, want 1", guard.claims)
	}
	if relRes.ReleaseTxID != "deadbeefrelease123" || len(confirmedPartial) != 64 {
		t.Fatalf("release result = %+v, partialSigLen=%d", relRes, len(confirmedPartial))
	}

	// 6. ReconcileRelease verifies completed payout read-only.
	recRes, err := releaser.ReconcileRelease(context.Background(), ReleaseInput{Exchange: "peachbitcoin", ContractID: contractID})
	if err != nil || !recRes.HasVerifiedPayout() || recRes.ReleaseTxID != "deadbeefrelease123" {
		t.Fatalf("ReconcileRelease = (%+v, %v)", recRes, err)
	}
}
func TestAuditPeach(t *testing.T) {
	c := &peach.Contract{ID: "c", EscrowVersion: peach.EscrowVersionV4, Escrow: "bc1qfixture", EscrowV4: &peach.EscrowV4ContractInfo{PeachFeeAddress: "fixture", SellerDataSubmitted: true}}
	result, err := (&Taker{}).finalizePeachEscrowV4(t.Context(), &peach.Client{}, peachSale{Offer: 42, Method: "SEPA", Currency: "EUR", Amount: 100, Minimum: 5, Buyer: "buyer", Seller: "seller"}, c)
	if err == nil && result.DepositAddress != "" {
		t.Fatalf("returned destination without required seller proof or keys")
	}
}

func TestAuditPeachTerms(t *testing.T) {
	id, other := int64(42), int64(93)
	sale := peachSale{Offer: id, Method: "SEPA", Currency: "EUR", Amount: 100, Minimum: 5, Buyer: "buyer", Seller: "seller"}
	valid := peach.Contract{ID: "c", BuyOffer69ID: &id, Amount: 100, Currency: "EUR", PaymentMethod: "SEPA", Price: 5,
		Buyer: peach.PublicUser{ID: "buyer"}, Seller: peach.PublicUser{ID: "seller"}, TradeStatus: "fundEscrow", EscrowVersion: peach.EscrowVersionV4, EscrowV4: &peach.EscrowV4ContractInfo{}}
	if err := sale.validate(&valid, "c"); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*peach.Contract){
		func(c *peach.Contract) { c.BuyOffer69ID = &other },
		func(c *peach.Contract) { c.ID = "other" },
		func(c *peach.Contract) { c.Seller.ID = "other" },
		func(c *peach.Contract) { c.Buyer.ID = "other" },
		func(c *peach.Contract) { c.Amount++ },
		func(c *peach.Contract) { c.Price = 4.99 },
		func(c *peach.Contract) { c.Currency = "USD" },
		func(c *peach.Contract) { c.PaymentMethod = "Wise" },
		func(c *peach.Contract) { c.TradeStatus = "tradeCompleted" },
		func(c *peach.Contract) { c.EscrowV4 = nil },
	} {
		changed := valid
		change(&changed)
		if sale.validate(&changed, "c") == nil {
			t.Fatalf("accepted changed contract: %+v", changed)
		}
	}
}

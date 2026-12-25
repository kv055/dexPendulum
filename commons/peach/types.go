// Package peach implements the Peach Bitcoin P2P marketplace protocol and REST
// API client (v1 + v069 + Escrow V4 MuSig2/Taproot + OpenPGP payment/chat
// encryption). It lives in commons so both taker and future maker services
// share one verified protocol implementation.
package peach

import (
	"encoding/json"
	"fmt"
	"time"
)

const (
	// DefaultBaseURL is the production Peach Bitcoin API base URL.
	DefaultBaseURL = "https://api.peachbitcoin.com"
	// DefaultBuildNumber is sent in the buildNumber header expected by Peach's API.
	DefaultBuildNumber = "690"

	// EscrowVersionSingleSig is escrow v2 (seller-only single-sig taproot for VIP sell offers).
	EscrowVersionSingleSig = 2
	// EscrowVersionV4 is escrow v4 (MuSig2(buyer, seller) + two hashlocked dispute leaves).
	EscrowVersionV4 = 4
	// EscrowVersionPreTrade is escrow v5 (non-VIP sell offer pre-trade escrow moved to v4).
	EscrowVersionPreTrade = 5

	// SellOfferAppVersion signals support for non-VIP Sell Offers (v5->v4).
	SellOfferAppVersion = 2
	// BuyOfferVersion is the version of newly created Buy Offers (escrow v4 ready).
	BuyOfferVersion = 3

	// DustLimit is the minimum non-dust output value in satoshis.
	DustLimit = 546
	// MaxReleaseFeeRate is the highest release fee rate (sat/vB) accepted by Peach clients.
	MaxReleaseFeeRate = 100
	// MaxPeachFee is the highest Peach fee share accepted for escrow v4 releases (10%).
	MaxPeachFee = 0.1
	// MaxReleaseMiningFeeShare is the max mining fee share of trade amount (10%).
	MaxReleaseMiningFeeShare = 0.1
	// MaxReleaseVSize is the worst-case release transaction vsize used for fee capping.
	MaxReleaseVSize = 142
	// KeyPathWitnessVSize is the witness vsize for a single Taproot key-path input.
	KeyPathWitnessVSize = 17
	// DisputeLeafWitnessWeight is the witness weight for one escrow v4 dispute leaf input.
	DisputeLeafWitnessWeight = 211
	// SegwitMarkerWeight is the segwit marker + flag weight.
	SegwitMarkerWeight = 2
	// PrefetchAccessTokenWindow refreshes auth tokens this long before expiry.
	PrefetchAccessTokenWindow = 5 * time.Minute
)

// APIError is an error returned by Peach's REST API.
type APIError struct {
	StatusCode int
	Code       string `json:"error"`
	Message    string `json:"message,omitempty"`
	Details    any    `json:"details,omitempty"`
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return fmt.Sprintf("peach api HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("peach api HTTP %d (%s)", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("peach api HTTP %d", e.StatusCode)
}

// InfoResponse is returned by GET /v1/info.
type InfoResponse struct {
	Peach struct {
		PGPPublicKey string `json:"pgpPublicKey"`
	} `json:"peach"`
	Fees struct {
		Escrow float64 `json:"escrow"`
	} `json:"fees"`
	PaymentMethods []PaymentMethodInfo `json:"paymentMethods"`
}

// PaymentMethodInfo describes one payment method supported by Peach.
type PaymentMethodInfo struct {
	ID         string   `json:"id"`
	Currencies []string `json:"currencies"`
	Countries  []string `json:"countries,omitempty"`
	Anonymous  bool     `json:"anonymous"`
}

// FeeEstimate is returned by GET /v1/estimateFees.
type FeeEstimate struct {
	FastestFee  float64 `json:"fastestFee"`
	HalfHourFee float64 `json:"halfHourFee"`
	HourFee     float64 `json:"hourFee"`
	EconomyFee  float64 `json:"economyFee"`
	MinimumFee  float64 `json:"minimumFee"`
}

// PGPPublicKeyProof pairs an armored PGP public key with the user's Peach ID
// signature over sha256(publicKey).
type PGPPublicKeyProof struct {
	PublicKey string `json:"publicKey"`
	Proof     string `json:"proof"`
}

// PublicUser is the public profile of a Peach user (GET /v1/user/:id).
type PublicUser struct {
	ID                string              `json:"id"`
	CreationDate      string              `json:"creationDate,omitempty"`
	Trades            int                 `json:"trades"`
	OpenedTrades      int                 `json:"openedTrades"`
	CanceledTrades    int                 `json:"canceledTrades"`
	Rating            float64             `json:"rating"`
	RatingCount       int                 `json:"ratingCount"`
	Medals            []string            `json:"medals,omitempty"`
	PGPPublicKey      string              `json:"pgpPublicKey,omitempty"`
	PGPPublicKeyProof string              `json:"pgpPublicKeyProof,omitempty"`
	PGPPublicKeys     []PGPPublicKeyProof `json:"pgpPublicKeys,omitempty"`
}

// SelfUser is returned by GET /v1/user/me.
type SelfUser struct {
	PublicUser
	FeeRate          any    `json:"feeRate,omitempty"`
	BonusPoints      int    `json:"bonusPoints,omitempty"`
	FreeTrades       int    `json:"freeTrades,omitempty"`
	MaxFreeTrades    int    `json:"maxFreeTrades,omitempty"`
	IsBatchingEnabled bool  `json:"isBatchingEnabled,omitempty"`
}

// TradingLimit is returned by GET /v1/user/me/tradingLimit.
type TradingLimit struct {
	Daily             float64 `json:"daily"`
	DailyAmount       float64 `json:"dailyAmount"`
	MonthlyAnonymous  float64 `json:"monthlyAnonymous"`
	MonthlyAnonAmount float64 `json:"monthlyAnonymousAmount"`
	Yearly            float64 `json:"yearly"`
	YearlyAmount      float64 `json:"yearlyAmount"`
}

// AuthRequest is the body of POST /v1/user/auth/ and POST /v1/user/register.
type AuthRequest struct {
	PublicKey string `json:"publicKey"`
	UniqueID  string `json:"uniqueId,omitempty"`
	Message   string `json:"message"`
	Signature string `json:"signature"`
}

// AuthResponse is returned by POST /v1/user/auth/ and POST /v1/user/register.
type AuthResponse struct {
	Expiry      int64  `json:"expiry"`
	AccessToken string `json:"accessToken"`
}

// UpdateUserRequest is the body of PATCH /v1/user.
type UpdateUserRequest struct {
	PublicKey    string `json:"publicKey,omitempty"`
	PGPPublicKey string `json:"pgpPublicKey,omitempty"`
	Signature    string `json:"signature,omitempty"`
	Message      string `json:"message,omitempty"`
	PGPSignature string `json:"pgpSignature,omitempty"`
	FCMToken     string `json:"fcmToken,omitempty"`
	ReferralCode string `json:"referralCode,omitempty"`
	FeeRate      any    `json:"feeRate,omitempty"`
}

// InstantTradeCriteria describes criteria for instant trading an offer.
type InstantTradeCriteria struct {
	MinReputation float64  `json:"minReputation"`
	MinTrades     int      `json:"minTrades"`
	Badges        []string `json:"badges"`
}

// OfferPaymentDataEntry stores hashed payment details for one payment method.
type OfferPaymentDataEntry struct {
	Hashes  []string `json:"hashes"`
	Country string   `json:"country,omitempty"`
}

// OfferPaymentData maps Peach payment method ID -> hashed payment details.
type OfferPaymentData map[string]OfferPaymentDataEntry

// BuyOffer69 is a Peach 0.69 buy offer (GET /v069/buyOffer/:id).
type BuyOffer69 struct {
	ID                             int64                 `json:"id"`
	AmountSats                     int64                 `json:"amountSats"`
	UserID                         string                `json:"userId"`
	Status                         string                `json:"status"`
	ReleaseAddress                 string                `json:"releaseAddress"`
	ReleaseAddressMessageSignature string                `json:"releaseAddressMessageSignature"`
	MinReputation                  *float64              `json:"minReputation,omitempty"`
	Premium                        float64               `json:"premium"`
	FreeTrade                      bool                  `json:"freeTrade"`
	MeansOfPayment                 map[string][]string   `json:"meansOfPayment"`
	InstantTradeCriteria           *InstantTradeCriteria `json:"instantTradeCriteria,omitempty"`
	CreationDate                   string                `json:"creationDate,omitempty"`
	ExpiryDate                     *int64                `json:"expiryDate,omitempty"`
	ExperienceLevelCriteria        string                `json:"experienceLevelCriteria,omitempty"`
	PublicKey                      *string               `json:"publicKey,omitempty"`
	InstantTradeSignature          *string               `json:"instantTradeSignature,omitempty"`
}

// BuyOffer69Listing extends BuyOffer69 with user & eligibility fields from GET /v069/buyOffer.
type BuyOffer69Listing struct {
	BuyOffer69
	TradeStatusNew           string     `json:"tradeStatusNew,omitempty"`
	User                     PublicUser `json:"user"`
	AllowedToInstantTrade    bool       `json:"allowedToInstantTrade"`
	HasPerformedTradeRequest bool       `json:"hasPerformedTradeRequest"`
}

// BuyOffersResponse is returned by GET /v069/buyOffer.
type BuyOffersResponse struct {
	Stats  json.RawMessage     `json:"stats"`
	Offers []BuyOffer69Listing `json:"offers"`
}

// FundingStatus is returned inside GET /v1/offer/:id/escrow.
type FundingStatus struct {
	Status         string  `json:"status"`
	Confirmations  int     `json:"confirmations,omitempty"`
	TxIDs          []string `json:"txIds"`
	Vouts          []uint32 `json:"vouts"`
	Amounts        []int64 `json:"amounts"`
	Expiry         int64   `json:"expiry,omitempty"`
	DerivationPath string  `json:"derivationPath,omitempty"`
}

// FundingStatusResponse is returned by GET /v1/offer/:id/escrow.
type FundingStatusResponse struct {
	OfferID       string        `json:"offerId"`
	Escrow        string        `json:"escrow"`
	ReturnAddress string        `json:"returnAddress"`
	Funding       FundingStatus `json:"funding"`
	UserConfirmed bool          `json:"userConfirmed"`
}

// SellOffer is a Peach sell offer.
type SellOffer struct {
	ID                    string              `json:"id"`
	Type                  string              `json:"type"`
	Amount                int64               `json:"amount"`
	Premium               float64             `json:"premium"`
	FixedPrice            *float64            `json:"fixedPrice,omitempty"`
	FixedPriceCurrency    string              `json:"fixedPriceCurrency,omitempty"`
	ReturnAddress         string              `json:"returnAddress,omitempty"`
	MeansOfPayment        map[string][]string `json:"meansOfPayment"`
	Escrow                string              `json:"escrow,omitempty"`
	EscrowVersion         int                 `json:"escrowVersion,omitempty"`
	Funding               FundingStatus       `json:"funding"`
	PublicKey             string              `json:"publicKey,omitempty"`
	TradeStatus           string              `json:"tradeStatus,omitempty"`
	ContractID            string              `json:"contractId,omitempty"`
	User                  PublicUser          `json:"user"`
	Prices                map[string]float64  `json:"prices,omitempty"`
	Online                bool                `json:"online"`
	Refunded              bool                `json:"refunded"`
	Released              bool                `json:"released"`
	FundingAmount         *int64              `json:"fundingAmount,omitempty"`
	MoveFeeRate           *int                `json:"moveFeeRate,omitempty"`
	MoveFee               *int64              `json:"moveFee,omitempty"`
	MoveTxID              string              `json:"moveTxId,omitempty"`
}

// EscrowV4Release carries the buyer's signed release data once the buyer marks payment made.
type EscrowV4Release struct {
	ReleaseTx                       string `json:"releaseTx"`
	BuyerPublicNonce                string `json:"buyerPublicNonce"`
	ReleaseAddressContractSignature string `json:"releaseAddressContractSignature"`
	SellerPublicNonce               string `json:"sellerPublicNonce"`
	SellerSecretNonceSealed         string `json:"sellerSecretNonceSealed"`
}

// EscrowV4PreTradeEscrow describes the funding of a non-VIP sell offer moved into escrow v4.
type EscrowV4PreTradeEscrow struct {
	TxID    string `json:"txId"`
	Vout    uint32 `json:"vout"`
	Value   int64  `json:"value"`
	MoveFee int64  `json:"moveFee"`
}

// EscrowV4ContractInfo holds escrow v4 state on a Contract.
type EscrowV4ContractInfo struct {
	BuyerPublicKey      string                  `json:"buyerPublicKey"`
	BuyerSecretHash     string                  `json:"buyerSecretHash"`
	PeachFeeAddress     string                  `json:"peachFeeAddress,omitempty"`
	SellerDataSubmitted bool                    `json:"sellerDataSubmitted"`
	SellerPublicKey     string                  `json:"sellerPublicKey,omitempty"`
	SellerLeafPublicKey string                  `json:"sellerLeafPublicKey,omitempty"`
	SellerSecretHash    string                  `json:"sellerSecretHash,omitempty"`
	SellerPublicNonce   string                  `json:"sellerPublicNonce,omitempty"`
	ReturnAddress       string                  `json:"returnAddress,omitempty"`
	ReleaseFeeRate      int                     `json:"releaseFeeRate,omitempty"`
	SellerDataSignature string                  `json:"sellerDataSignature,omitempty"`
	BuyerHasSigned      bool                    `json:"buyerHasSigned"`
	Release             *EscrowV4Release        `json:"release,omitempty"`
	OriginSellOfferID   *int64                  `json:"originSellOfferId,omitempty"`
	MoveTxID            string                  `json:"moveTxId,omitempty"`
	PreTradeEscrow      *EscrowV4PreTradeEscrow `json:"preTradeEscrow,omitempty"`
}

// EscrowV4SellerData is sent to POST /v1/contract/:id/escrowV4/seller.
type EscrowV4SellerData struct {
	SellerPublicKey        string `json:"sellerPublicKey"`
	SellerLeafPublicKey    string `json:"sellerLeafPublicKey"`
	EscrowSecretEncrypted  string `json:"escrowSecretEncrypted"`
	EscrowSecretSignature  string `json:"escrowSecretSignature"`
	MusigPublicNonce       string `json:"musigPublicNonce"`
	MusigSecretNonceSealed string `json:"musigSecretNonceSealed"`
	ReturnAddress          string `json:"returnAddress"`
	ReleaseFeeRate         int    `json:"releaseFeeRate"`
	SellerDataSignature    string `json:"sellerDataSignature"`
	MoveTx                 string `json:"moveTx,omitempty"`
}

// EscrowV4SellerDataResponse is returned by POST /v1/contract/:id/escrowV4/seller.
type EscrowV4SellerDataResponse struct {
	Escrow   string `json:"escrow"`
	MoveTxID string `json:"moveTxId,omitempty"`
}

// Contract is the full Peach trade contract (GET /v1/contract/:id).
type Contract struct {
	ID                                   string                `json:"id"`
	CreationDate                         string                `json:"creationDate,omitempty"`
	LastModified                         string                `json:"lastModified,omitempty"`
	Seller                               PublicUser            `json:"seller"`
	Buyer                                PublicUser            `json:"buyer"`
	SymmetricKeyEncrypted                string                `json:"symmetricKeyEncrypted"`
	SymmetricKeySignature                string                `json:"symmetricKeySignature"`
	Amount                               int64                 `json:"amount"`
	Currency                             string                `json:"currency"`
	Price                                float64               `json:"price"`
	PriceCHF                             float64               `json:"priceCHF,omitempty"`
	Premium                              float64               `json:"premium"`
	PaymentMethod                        string                `json:"paymentMethod"`
	PaymentDataEncrypted                 string                `json:"paymentDataEncrypted"`
	PaymentDataSignature                 string                `json:"paymentDataSignature"`
	BuyerPaymentDataEncrypted            string                `json:"buyerPaymentDataEncrypted"`
	BuyerPaymentDataSignature            string                `json:"buyerPaymentDataSignature"`
	HashedPaymentData                    []string              `json:"hashedPaymentData,omitempty"`
	BuyerHashedPaymentData               []string              `json:"buyerHashedPaymentData,omitempty"`
	Country                              string                `json:"country,omitempty"`
	PaymentMade                          *string               `json:"paymentMade"`
	PaymentConfirmed                     *string               `json:"paymentConfirmed"`
	PaymentExpectedBy                    string                `json:"paymentExpectedBy,omitempty"`
	Escrow                               string                `json:"escrow"`
	EscrowVersion                        int                   `json:"escrowVersion,omitempty"`
	EscrowV4                             *EscrowV4ContractInfo `json:"escrowV4,omitempty"`
	ReleaseAddress                       string                `json:"releaseAddress"`
	ReleaseAddressMessageSignature       string                `json:"releaseAddressMessageSignature,omitempty"`
	PeachUserSignature                   string                `json:"peachUserSignature,omitempty"`
	MustValidateBuyerReleaseProofs       bool                  `json:"mustValidateBuyerReleaseProofs,omitempty"`
	ValidateEncryptedTradeDetails        bool                  `json:"validateEncryptedTradeDetails,omitempty"`
	EncryptedTradeDetails                string                `json:"encryptedTradeDetails,omitempty"`
	EncryptedTradeDetailsBuyerSignature  string                `json:"encryptedTradeDetailsBuyerSignature,omitempty"`
	EncryptedTradeDetailsSellerSignature string                `json:"encryptedTradeDetailsSellerSignature,omitempty"`
	BuyOfferInstantTradeSignature        *string               `json:"buyOfferInstantTradeSignature,omitempty"`
	ReleaseTransaction                   string                `json:"releaseTransaction,omitempty"`
	ReleaseTxID                          string                `json:"releaseTxId,omitempty"`
	ReleasePsbt                          string                `json:"releasePsbt,omitempty"`
	BatchID                              string                `json:"batchId,omitempty"`
	DisputeActive                        bool                  `json:"disputeActive"`
	DisputeDate                          *string               `json:"disputeDate,omitempty"`
	DisputeReason                        string                `json:"disputeReason,omitempty"`
	DisputeOutcome                       string                `json:"disputeOutcome,omitempty"`
	DisputeWinner                        string                `json:"disputeWinner,omitempty"`
	CancelationRequested                 bool                  `json:"cancelationRequested,omitempty"`
	Canceled                             bool                  `json:"canceled"`
	CanceledBy                           string                `json:"canceledBy,omitempty"`
	BuyerFee                             float64               `json:"buyerFee"`
	SellerFee                            float64               `json:"sellerFee"`
	TradeStatus                          string                `json:"tradeStatus"`
	IsChatActive                         bool                  `json:"isChatActive"`
	UnreadMessages                       int                   `json:"unreadMessages"`
	PaymentDataEncryptionMethod          string                `json:"paymentDataEncryptionMethod,omitempty"`
	BuyOffer69ID                         *int64                `json:"buyOffer69Id,omitempty"`
}

// ContractSummary is returned by GET /v1/contracts/summary.
type ContractSummary struct {
	ID            string  `json:"id"`
	OfferID       string  `json:"offerId"`
	Type          string  `json:"type"`
	TradeStatus   string  `json:"tradeStatus"`
	Amount        int64   `json:"amount"`
	Price         float64 `json:"price"`
	Currency      string  `json:"currency"`
	ReleaseTxID   string  `json:"releaseTxId,omitempty"`
	DisputeWinner string  `json:"disputeWinner,omitempty"`
	IsChatActive  bool    `json:"isChatActive"`
	Premium       float64 `json:"premium"`
}

// PerformInstantTradeBuyOfferRequest is sent to POST /v069/buyOffer/:id/performInstantTrade.
type PerformInstantTradeBuyOfferRequest struct {
	PaymentMethod         string           `json:"paymentMethod"`
	Currency              string           `json:"currency"`
	PaymentDataHashed     OfferPaymentData `json:"paymentDataHashed"`
	PaymentDataEncrypted  string           `json:"paymentDataEncrypted"`
	PaymentDataSignature  string           `json:"paymentDataSignature"`
	SymmetricKeyEncrypted string           `json:"symmetricKeyEncrypted"`
	SymmetricKeySignature string           `json:"symmetricKeySignature"`
	MaxMiningFeeRate      *int             `json:"maxMiningFeeRate,omitempty"`
	EscrowVersion         int              `json:"escrowVersion"`
}

// PerformBuyOfferTradeRequest is sent to POST /v069/buyOffer/:id/tradeRequestPerformed.
type PerformBuyOfferTradeRequest struct {
	PaymentMethod                        string           `json:"paymentMethod"`
	Currency                             string           `json:"currency"`
	PaymentDataHashed                    OfferPaymentData `json:"paymentDataHashed"`
	PaymentDataEncrypted                 string           `json:"paymentDataEncrypted"`
	PaymentDataSignature                 string           `json:"paymentDataSignature"`
	SymmetricKeyEncrypted                string           `json:"symmetricKeyEncrypted"`
	SymmetricKeySignature                string           `json:"symmetricKeySignature"`
	MaxMiningFeeRate                     *int             `json:"maxMiningFeeRate,omitempty"`
	EscrowVersion                        int              `json:"escrowVersion"`
	EncryptedTradeDetails                string           `json:"encryptedTradeDetails"`
	EncryptedTradeDetailsSellerSignature string           `json:"encryptedTradeDetailsSellerSignature"`
}

// BuyOffer69TradeRequest is returned by trade request endpoints on buy offers.
type BuyOffer69TradeRequest struct {
	ID                                   int64   `json:"id"`
	BuyOfferID                           int64   `json:"buyOfferId"`
	UserID                               string  `json:"userId"`
	PaymentMethod                        string  `json:"paymentMethod"`
	Currency                             string  `json:"currency"`
	Price                                float64 `json:"price"`
	EncryptedTradeDetails                string  `json:"encryptedTradeDetails,omitempty"`
	EncryptedTradeDetailsSellerSignature string  `json:"encryptedTradeDetailsSellerSignature,omitempty"`
}

// HasTurnedToMyContractResponse is returned by GET /v069/buyOffer/:id/hasTurnedToMyContract.
type HasTurnedToMyContractResponse struct {
	Success  bool      `json:"success"`
	Contract *Contract `json:"contract,omitempty"`
}

// ConfirmPaymentSellerRequest is sent to POST /v1/contract/:id/payment/confirm by the seller.
type ConfirmPaymentSellerRequest struct {
	ReleaseTransactionSignature string `json:"releaseTransactionSignature,omitempty"`
	BatchReleasePsbt            string `json:"batchReleasePsbt,omitempty"`
	MusigPartialSignature       string `json:"musigPartialSignature,omitempty"`
}

// ConfirmPaymentSellerResponse is returned by POST /v1/contract/:id/payment/confirm.
type ConfirmPaymentSellerResponse struct {
	Success bool   `json:"success"`
	TxID    string `json:"txId,omitempty"`
	BatchID string `json:"batchId,omitempty"`
}

// ConfirmPaymentBuyerRequest is sent to POST /v1/contract/:id/payment/confirm by the buyer.
type ConfirmPaymentBuyerRequest struct {
	BuyerOnlyEscrowReleaseTx        string `json:"buyerOnlyEscrowReleaseTx,omitempty"`
	ReleaseAddress                  string `json:"releaseAddress,omitempty"`
	ReleaseAddressMessageSignature  string `json:"releaseAddressMessageSignature,omitempty"`
	PeachUserSignature              string `json:"peachUserSignature,omitempty"`
	EscrowV4ReleaseTx               string `json:"escrowV4ReleaseTx,omitempty"`
	MusigPublicNonce                string `json:"musigPublicNonce,omitempty"`
	MusigPartialSignature           string `json:"musigPartialSignature,omitempty"`
	ReleaseAddressContractSignature string `json:"releaseAddressContractSignature,omitempty"`
}

// PostSellOfferRequest is sent to POST /v1/offer (for maker sell offers).
type PostSellOfferRequest struct {
	Type                    string                `json:"type"`
	MeansOfPayment          map[string][]string   `json:"meansOfPayment"`
	PaymentData             OfferPaymentData      `json:"paymentData"`
	Amount                  int64                 `json:"amount"`
	Premium                 float64               `json:"premium"`
	FixedPrice              *float64              `json:"fixedPrice,omitempty"`
	FixedPriceCurrency      string                `json:"fixedPriceCurrency,omitempty"`
	ReturnAddress           string                `json:"returnAddress"`
	Multi                   *int                  `json:"multi,omitempty"`
	InstantTradeCriteria    *InstantTradeCriteria `json:"instantTradeCriteria,omitempty"`
	ExperienceLevelCriteria string                `json:"experienceLevelCriteria,omitempty"`
	EscrowVersion           int                   `json:"escrowVersion"`
	Version                 int                   `json:"version"`
}

// CreateBuyOfferRequest is sent to POST /v069/buyOffer (for maker buy offers).
type CreateBuyOfferRequest struct {
	Amount                          int64                 `json:"amount"`
	MeansOfPayment                  map[string][]string   `json:"meansOfPayment"`
	PaymentData                     OfferPaymentData      `json:"paymentData"`
	ReleaseAddresses                []string              `json:"releaseAddresses,omitempty"`
	ReleaseAddressMessageSignatures []string              `json:"releaseAddressMessageSignatures,omitempty"`
	PeachUserSignatures             []string              `json:"peachUserSignatures,omitempty"`
	Premium                         float64               `json:"premium"`
	MinReputation                   *float64              `json:"minReputation,omitempty"`
	InstantTradeCriteria            *InstantTradeCriteria `json:"instantTradeCriteria,omitempty"`
	ExperienceLevelCriteria         string                `json:"experienceLevelCriteria,omitempty"`
	Multi                           *int                  `json:"multi,omitempty"`
	Version                         int                   `json:"version"`
}

// CreateEscrowRequest is sent to POST /v1/offer/:id/escrow.
type CreateEscrowRequest struct {
	PublicKey     string `json:"publicKey"`
	ReturnAddress string `json:"returnAddress,omitempty"`
}

// CreateEscrowResponse is returned by POST /v1/offer/:id/escrow.
type CreateEscrowResponse struct {
	OfferID string `json:"offerId"`
	Escrow  string `json:"escrow"`
	Funding FundingStatus `json:"funding"`
}

// ChatMessage is one entry returned by GET /v1/contract/:id/chat.
type ChatMessage struct {
	RoomID    string   `json:"roomId"`
	From      string   `json:"from"`
	Date      string   `json:"date"`
	Message   string   `json:"message"`
	ReadBy    []string `json:"readBy"`
	Signature string   `json:"signature"`
}

// EscrowV4RefundRequest is sent to POST /v1/contract/:id/escrowV4Refund.
type EscrowV4RefundRequest struct {
	RefundTx   string   `json:"refundTx"`
	Signatures []string `json:"signatures"`
}

// EscrowV4DisputeReleaseRequest is sent to POST /v1/contract/:id/escrowV4DisputeRelease.
type EscrowV4DisputeReleaseRequest struct {
	ReleaseTx  string   `json:"releaseTx"`
	Signatures []string `json:"signatures"`
}

// RaiseDisputeRequest is sent to POST /v1/contract/:id/dispute.
type RaiseDisputeRequest struct {
	Email                      string `json:"email,omitempty"`
	Reason                     string `json:"reason"`
	Message                    string `json:"message,omitempty"`
	SymmetricKeyEncrypted      string `json:"symmetricKeyEncrypted"`
	PaymentDataSellerEncrypted string `json:"paymentDataSellerEncrypted,omitempty"`
	PaymentDataBuyerEncrypted  string `json:"paymentDataBuyerEncrypted,omitempty"`
}

package peach

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxResponseBytes = 8 << 20

// ClientConfig configures a Peach API client.
type ClientConfig struct {
	BaseURL     string
	BuildNumber string
	UserAgent   string
	UniqueID    string
	HTTPClient  *http.Client
	NonceGuard  NonceUseGuard
}

// Client is a thread-safe REST client for the Peach Bitcoin API (v1 + v069).
// It manages challenge-response auth tokens, PGP key registration, and caches
// public server metadata (Peach PGP public key) automatically.
type Client struct {
	baseURL     string
	buildNumber string
	userAgent   string
	uniqueID    string
	http        *http.Client
	identity    *Identity
	nonceGuard  NonceUseGuard

	authMu      sync.Mutex
	accessToken string
	tokenExpiry time.Time

	infoMu    sync.Mutex
	cachedPGP string

	pgpMu         sync.Mutex
	pgpRegistered bool
}

// NewClient creates a Peach API client authenticated by identity.
// identity may be nil for strictly public endpoints.
func NewClient(identity *Identity, cfg ClientConfig) *Client {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	buildNum := strings.TrimSpace(cfg.BuildNumber)
	if buildNum == "" {
		buildNum = DefaultBuildNumber
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	guard := cfg.NonceGuard
	if guard == nil {
		guard = NewMemoryNonceGuard()
	}
	return &Client{
		baseURL:     baseURL,
		buildNumber: buildNum,
		userAgent:   strings.TrimSpace(cfg.UserAgent),
		uniqueID:    strings.TrimSpace(cfg.UniqueID),
		http:        httpClient,
		identity:    identity,
		nonceGuard:  guard,
	}
}

// Identity returns the client's cryptographic identity (nil for public-only clients).
func (c *Client) Identity() *Identity { return c.identity }

// NonceGuard returns the client's MuSig2 one-shot nonce guard.
func (c *Client) NonceGuard() NonceUseGuard { return c.nonceGuard }

// UserID returns the Peach user ID hex string, or "" when no identity is set.
func (c *Client) UserID() string {
	if c == nil || c.identity == nil {
		return ""
	}
	return c.identity.UserID()
}

// BaseURL returns the configured API base URL.
func (c *Client) BaseURL() string { return c.baseURL }

// ---------- Authentication & Account Registration ----------

func (c *Client) authPayload() AuthRequest {
	msg := fmt.Sprintf("Peach Registration %d", time.Now().UnixMilli())
	return AuthRequest{
		PublicKey: c.identity.UserID(),
		UniqueID:  c.uniqueID,
		Message:   msg,
		Signature: c.identity.SignPeachUserMessage(msg),
	}
}

// Authenticate exchanges a signed Peach ID challenge for a bearer/Basic token.
// If the user does not exist yet (HTTP 404 / NOT_FOUND), callers can invoke Register.
func (c *Client) Authenticate(ctx context.Context) (*AuthResponse, error) {
	if c.identity == nil {
		return nil, errors.New("peach: identity is required to authenticate")
	}
	var resp AuthResponse
	if err := c.doPublic(ctx, http.MethodPost, "/v1/user/auth/", c.authPayload(), &resp); err != nil {
		return nil, err
	}
	c.setAccessToken(resp)
	return &resp, nil
}

// Register creates a new Peach user account for the client's Identity.
func (c *Client) Register(ctx context.Context) (*AuthResponse, error) {
	if c.identity == nil {
		return nil, errors.New("peach: identity is required to register")
	}
	var resp AuthResponse
	if err := c.doPublic(ctx, http.MethodPost, "/v1/user/register", c.authPayload(), &resp); err != nil {
		return nil, err
	}
	c.setAccessToken(resp)
	return &resp, nil
}

func (c *Client) setAccessToken(resp AuthResponse) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	c.accessToken = "Basic " + resp.AccessToken
	if resp.Expiry > 0 {
		c.tokenExpiry = time.UnixMilli(resp.Expiry)
	} else {
		c.tokenExpiry = time.Now().Add(55 * time.Minute)
	}
}

func (c *Client) clearAccessToken() {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	c.accessToken = ""
	c.tokenExpiry = time.Time{}
}

func (c *Client) ensureAuthToken(ctx context.Context) (string, error) {
	if c.identity == nil {
		return "", errors.New("peach: identity is required for private endpoints")
	}
	c.authMu.Lock()
	if c.accessToken != "" && time.Now().Add(PrefetchAccessTokenWindow).Before(c.tokenExpiry) {
		tok := c.accessToken
		c.authMu.Unlock()
		return tok, nil
	}
	c.authMu.Unlock()

	resp, err := c.Authenticate(ctx)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || strings.EqualFold(apiErr.Code, "NOT_FOUND")) {
			resp, err = c.Register(ctx)
		}
		if err != nil {
			return "", err
		}
	}
	return "Basic " + resp.AccessToken, nil
}

// EnsurePGPRegistered ensures our identity's PGP public key is registered and
// proven on the Peach user account (idempotent; cached after first confirmation).
func (c *Client) EnsurePGPRegistered(ctx context.Context) (*SelfUser, error) {
	if c.identity == nil {
		return nil, errors.New("peach: identity is required")
	}
	self, err := c.GetSelfUser(ctx)
	if err != nil {
		return nil, err
	}
	wantPub := c.identity.PGPPublicKey()
	for _, entry := range self.PGPPublicKeys {
		if entry.PublicKey == wantPub && VerifyPeachUserSignature(entry.PublicKey, self.ID, entry.Proof) {
			c.pgpMu.Lock()
			c.pgpRegistered = true
			c.pgpMu.Unlock()
			return self, nil
		}
	}

	msg := fmt.Sprintf("Peach new PGP key %d", time.Now().UnixMilli())
	pgpSig, err := c.identity.SignDetached(msg)
	if err != nil {
		return nil, fmt.Errorf("peach: sign pgp update message: %w", err)
	}
	req := UpdateUserRequest{
		PublicKey:    c.identity.UserID(),
		PGPPublicKey: wantPub,
		Signature:    c.identity.SignPeachUserMessage(wantPub),
		Message:      msg,
		PGPSignature: pgpSig,
	}
	if err := c.UpdateUser(ctx, req); err != nil {
		return nil, fmt.Errorf("peach: register PGP key: %w", err)
	}
	c.pgpMu.Lock()
	c.pgpRegistered = true
	c.pgpMu.Unlock()
	return c.GetSelfUser(ctx)
}

// ---------- Public Endpoints ----------

// GetInfo fetches GET /v1/info (Peach PGP public key, fees, payment methods).
func (c *Client) GetInfo(ctx context.Context) (*InfoResponse, error) {
	var resp InfoResponse
	if err := c.doPublic(ctx, http.MethodGet, "/v1/info", nil, &resp); err != nil {
		return nil, err
	}
	if resp.Peach.PGPPublicKey != "" {
		c.infoMu.Lock()
		c.cachedPGP = resp.Peach.PGPPublicKey
		c.infoMu.Unlock()
	}
	return &resp, nil
}

// PeachPGPPublicKey returns Peach's server PGP public key, fetching /v1/info once.
func (c *Client) PeachPGPPublicKey(ctx context.Context) (string, error) {
	c.infoMu.Lock()
	if c.cachedPGP != "" {
		k := c.cachedPGP
		c.infoMu.Unlock()
		return k, nil
	}
	c.infoMu.Unlock()

	info, err := c.GetInfo(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(info.Peach.PGPPublicKey) == "" {
		return "", errors.New("peach: /v1/info returned empty pgpPublicKey")
	}
	return info.Peach.PGPPublicKey, nil
}

// GetFeeEstimate fetches GET /v1/estimateFees.
func (c *Client) GetFeeEstimate(ctx context.Context) (*FeeEstimate, error) {
	var resp FeeEstimate
	if err := c.doPublic(ctx, http.MethodGet, "/v1/estimateFees", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetMarketPrices fetches GET /v1/market/prices.
func (c *Client) GetMarketPrices(ctx context.Context) (map[string]float64, error) {
	var resp map[string]float64
	if err := c.doPublic(ctx, http.MethodGet, "/v1/market/prices", nil, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// GetPublicUser fetches GET /v1/user/:id.
func (c *Client) GetPublicUser(ctx context.Context, userID string) (*PublicUser, error) {
	var resp PublicUser
	if err := c.doPublic(ctx, http.MethodGet, "/v1/user/"+url.PathEscape(strings.TrimSpace(userID)), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---------- Private User Endpoints ----------

// GetSelfUser fetches GET /v1/user/me.
func (c *Client) GetSelfUser(ctx context.Context) (*SelfUser, error) {
	var resp SelfUser
	if err := c.doPrivate(ctx, http.MethodGet, "/v1/user/me", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// UpdateUser updates the authenticated user (e.g. registering a PGP public key).
func (c *Client) UpdateUser(ctx context.Context, req UpdateUserRequest) error {
	return c.doPrivate(ctx, http.MethodPatch, "/v1/user", req, nil)
}

// GetTradingLimit fetches GET /v1/user/me/tradingLimit.
func (c *Client) GetTradingLimit(ctx context.Context) (*TradingLimit, error) {
	var resp TradingLimit
	if err := c.doPrivate(ctx, http.MethodGet, "/v1/user/me/tradingLimit", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---------- Peach 0.69 Buy Offer Endpoints (Taker = Seller, Maker = Buyer) ----------

// GetBuyOffers lists buy offers via GET /v069/buyOffer.
func (c *Client) GetBuyOffers(ctx context.Context, query url.Values) (*BuyOffersResponse, error) {
	path := "/v069/buyOffer"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var resp BuyOffersResponse
	if err := c.doPrivate(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetBuyOfferByID fetches GET /v069/buyOffer/:id.
func (c *Client) GetBuyOfferByID(ctx context.Context, buyOfferID string) (*BuyOffer69, error) {
	var resp BuyOffer69
	if err := c.doPrivate(ctx, http.MethodGet, "/v069/buyOffer/"+url.PathEscape(strings.TrimSpace(buyOfferID)), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CanPerformInstantTradeWithBuyOffer checks GET /v069/buyOffer/:id/canPerformInstantTrade.
func (c *Client) CanPerformInstantTradeWithBuyOffer(ctx context.Context, buyOfferID string) (bool, error) {
	var resp struct {
		Result bool `json:"result"`
	}
	if err := c.doPrivate(ctx, http.MethodGet, "/v069/buyOffer/"+url.PathEscape(strings.TrimSpace(buyOfferID))+"/canPerformInstantTrade", nil, &resp); err != nil {
		return false, err
	}
	return resp.Result, nil
}

// PerformInstantTradeWithBuyOffer executes POST /v069/buyOffer/:id/performInstantTrade
// and immediately creates a Contract (escrow v4).
func (c *Client) PerformInstantTradeWithBuyOffer(ctx context.Context, buyOfferID string, req PerformInstantTradeBuyOfferRequest) (*Contract, error) {
	if req.EscrowVersion == 0 {
		req.EscrowVersion = EscrowVersionV4
	}
	var resp Contract
	if err := c.doPrivate(ctx, http.MethodPost, "/v069/buyOffer/"+url.PathEscape(strings.TrimSpace(buyOfferID))+"/performInstantTrade", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PerformBuyOfferTradeRequest sends POST /v069/buyOffer/:id/tradeRequestPerformed.
func (c *Client) PerformBuyOfferTradeRequest(ctx context.Context, buyOfferID string, req PerformBuyOfferTradeRequest) (*BuyOffer69TradeRequest, error) {
	if req.EscrowVersion == 0 {
		req.EscrowVersion = EscrowVersionV4
	}
	var resp BuyOffer69TradeRequest
	if err := c.doPrivate(ctx, http.MethodPost, "/v069/buyOffer/"+url.PathEscape(strings.TrimSpace(buyOfferID))+"/tradeRequestPerformed", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RemovePerformedBuyOfferTradeRequest cancels a pending trade request on a buy offer.
func (c *Client) RemovePerformedBuyOfferTradeRequest(ctx context.Context, buyOfferID string) error {
	return c.doPrivate(ctx, http.MethodDelete, "/v069/buyOffer/"+url.PathEscape(strings.TrimSpace(buyOfferID))+"/tradeRequestPerformed/", nil, nil)
}

// HasBuyOfferTurnedToMyContract checks GET /v069/buyOffer/:id/hasTurnedToMyContract.
func (c *Client) HasBuyOfferTurnedToMyContract(ctx context.Context, buyOfferID string) (*HasTurnedToMyContractResponse, error) {
	var resp HasTurnedToMyContractResponse
	if err := c.doPrivate(ctx, http.MethodGet, "/v069/buyOffer/"+url.PathEscape(strings.TrimSpace(buyOfferID))+"/hasTurnedToMyContract", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreateBuyOffer creates a new Peach 0.69 Buy Offer (maker side).
func (c *Client) CreateBuyOffer(ctx context.Context, req CreateBuyOfferRequest) ([]int64, error) {
	if req.Version == 0 {
		req.Version = BuyOfferVersion
	}
	var resp struct {
		IDs []int64 `json:"ids"`
	}
	if err := c.doPrivate(ctx, http.MethodPost, "/v069/buyOffer", req, &resp); err != nil {
		return nil, err
	}
	return resp.IDs, nil
}

// DeleteBuyOffer cancels/deletes a Peach 0.69 Buy Offer (maker side).
func (c *Client) DeleteBuyOffer(ctx context.Context, buyOfferID string) error {
	return c.doPrivate(ctx, http.MethodDelete, "/v069/buyOffer/"+url.PathEscape(strings.TrimSpace(buyOfferID)), nil, nil)
}

// ---------- Sell Offer & Escrow Endpoints (Maker & Shared) ----------

// PostSellOffer posts a new sell offer via POST /v1/offer (maker side).
func (c *Client) PostSellOffer(ctx context.Context, req PostSellOfferRequest) (*SellOffer, error) {
	if req.Type == "" {
		req.Type = "ask"
	}
	if req.EscrowVersion == 0 {
		req.EscrowVersion = EscrowVersionSingleSig
	}
	if req.Version == 0 {
		req.Version = SellOfferAppVersion
	}
	var resp SellOffer
	if err := c.doPrivate(ctx, http.MethodPost, "/v1/offer", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetSellOfferByID fetches GET /v069/sellOffer/:id.
func (c *Client) GetSellOfferByID(ctx context.Context, sellOfferID string) (*SellOffer, error) {
	var resp SellOffer
	if err := c.doPrivate(ctx, http.MethodGet, "/v069/sellOffer/"+url.PathEscape(strings.TrimSpace(sellOfferID)), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreateEscrow initializes escrow for a sell offer via POST /v1/offer/:id/escrow.
func (c *Client) CreateEscrow(ctx context.Context, offerID string, req CreateEscrowRequest) (*CreateEscrowResponse, error) {
	var resp CreateEscrowResponse
	if err := c.doPrivate(ctx, http.MethodPost, "/v1/offer/"+url.PathEscape(strings.TrimSpace(offerID))+"/escrow", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetFundingStatus fetches GET /v1/offer/:id/escrow.
func (c *Client) GetFundingStatus(ctx context.Context, offerID string) (*FundingStatusResponse, error) {
	var resp FundingStatusResponse
	if err := c.doPrivate(ctx, http.MethodGet, "/v1/offer/"+url.PathEscape(strings.TrimSpace(offerID))+"/escrow", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ConfirmEscrow confirms escrow funding via POST /v1/offer/:id/escrow/confirm.
func (c *Client) ConfirmEscrow(ctx context.Context, offerID string) error {
	return c.doPrivate(ctx, http.MethodPost, "/v1/offer/"+url.PathEscape(strings.TrimSpace(offerID))+"/escrow/confirm", nil, nil)
}

// CancelOffer cancels an offer via POST /v1/offer/:id/cancel.
func (c *Client) CancelOffer(ctx context.Context, offerID string) error {
	return c.doPrivate(ctx, http.MethodPost, "/v1/offer/"+url.PathEscape(strings.TrimSpace(offerID))+"/cancel", nil, nil)
}

// ---------- Contract Endpoints ----------

// GetContract fetches GET /v1/contract/:id.
func (c *Client) GetContract(ctx context.Context, contractID string) (*Contract, error) {
	var resp Contract
	if err := c.doPrivate(ctx, http.MethodGet, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID)), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetContractSummaries fetches GET /v1/contracts/summary.
func (c *Client) GetContractSummaries(ctx context.Context) ([]ContractSummary, error) {
	var resp []ContractSummary
	if err := c.doPrivate(ctx, http.MethodGet, "/v1/contracts/summary", nil, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PostEscrowV4SellerData submits the seller's Escrow V4 keys, sealed nonce,
// encrypted dispute secret, return address, and release fee rate.
func (c *Client) PostEscrowV4SellerData(ctx context.Context, contractID string, data EscrowV4SellerData) (*EscrowV4SellerDataResponse, error) {
	var resp EscrowV4SellerDataResponse
	if err := c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/escrowV4/seller", data, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ConfirmPaymentSeller confirms fiat receipt and submits the seller's release
// signature (MuSig2 partial sig for escrow v4) via POST /v1/contract/:id/payment/confirm.
func (c *Client) ConfirmPaymentSeller(ctx context.Context, contractID string, req ConfirmPaymentSellerRequest) (*ConfirmPaymentSellerResponse, error) {
	var resp ConfirmPaymentSellerResponse
	if err := c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/payment/confirm", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ConfirmPaymentBuyer confirms fiat sent and submits the buyer's release tx &
// MuSig2 partial signature via POST /v1/contract/:id/payment/confirm.
func (c *Client) ConfirmPaymentBuyer(ctx context.Context, contractID string, req ConfirmPaymentBuyerRequest) error {
	return c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/payment/confirm", req, nil)
}

// PostEscrowV4Refund submits a seller leaf-spend refund transaction.
func (c *Client) PostEscrowV4Refund(ctx context.Context, contractID string, req EscrowV4RefundRequest) (string, error) {
	var resp struct {
		Success bool   `json:"success"`
		TxID    string `json:"txId"`
	}
	if err := c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/escrowV4Refund", req, &resp); err != nil {
		return "", err
	}
	return resp.TxID, nil
}

// PostEscrowV4DisputeRelease submits a buyer leaf-spend dispute claim transaction.
func (c *Client) PostEscrowV4DisputeRelease(ctx context.Context, contractID string, req EscrowV4DisputeReleaseRequest) (string, error) {
	var resp struct {
		Success bool   `json:"success"`
		TxID    string `json:"txId"`
	}
	if err := c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/escrowV4DisputeRelease", req, &resp); err != nil {
		return "", err
	}
	return resp.TxID, nil
}

// CancelContract requests contract cancellation.
func (c *Client) CancelContract(ctx context.Context, contractID string, satsPerByte *int) error {
	body := map[string]any{}
	if satsPerByte != nil {
		body["satsPerByte"] = *satsPerByte
	}
	return c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/cancel", body, nil)
}

// RaiseDispute opens a mediation dispute on a contract.
func (c *Client) RaiseDispute(ctx context.Context, contractID string, req RaiseDisputeRequest) error {
	return c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/dispute", req, nil)
}

// RateUser submits a counterparty rating (+1 or -1) signed with Peach ID key.
func (c *Client) RateUser(ctx context.Context, contractID string, rating int) error {
	if c.identity == nil {
		return errors.New("peach: identity is required")
	}
	msg := fmt.Sprintf("Peach Rating %s %d", contractID, rating)
	body := map[string]any{
		"rating":    rating,
		"signature": c.identity.SignPeachUserMessage(msg),
	}
	return c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/user/rate", body, nil)
}

// GetChat fetches one page of encrypted contract chat messages.
func (c *Client) GetChat(ctx context.Context, contractID string, page int) ([]ChatMessage, error) {
	path := fmt.Sprintf("/v1/contract/%s/chat?page=%s", url.PathEscape(strings.TrimSpace(contractID)), strconv.Itoa(page))
	var resp []ChatMessage
	if err := c.doPrivate(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PostChat sends an encrypted, signed chat message on a contract.
func (c *Client) PostChat(ctx context.Context, contractID, encryptedMessage, signature string) error {
	body := map[string]string{
		"message":   encryptedMessage,
		"signature": signature,
	}
	return c.doPrivate(ctx, http.MethodPost, "/v1/contract/"+url.PathEscape(strings.TrimSpace(contractID))+"/chat", body, nil)
}

// ---------- High-Level Contract Helpers ----------

// DecryptContractSymmetricKey decrypts contract.SymmetricKeyEncrypted and
// verifies its PGP signature against the participants' proven PGP keys.
func (c *Client) DecryptContractSymmetricKey(contract *Contract) (string, error) {
	if c.identity == nil {
		return "", errors.New("peach: identity is required")
	}
	if contract == nil || strings.TrimSpace(contract.SymmetricKeyEncrypted) == "" {
		return "", errors.New("peach: contract missing symmetricKeyEncrypted")
	}
	signers := append(UserProvenPGPPublicKeys(contract.Seller), UserProvenPGPPublicKeys(contract.Buyer)...)
	return c.identity.DecryptSymmetricKey(contract.SymmetricKeyEncrypted, contract.SymmetricKeySignature, signers)
}

// DecryptCounterpartyPaymentData decrypts the buyer's (or seller's) encrypted
// payment data JSON from the contract using the contract's symmetric key.
func (c *Client) DecryptCounterpartyPaymentData(contract *Contract) (json.RawMessage, error) {
	if contract == nil {
		return nil, errors.New("peach: nil contract")
	}
	symKey, err := c.DecryptContractSymmetricKey(contract)
	if err != nil {
		return nil, err
	}
	var encrypted string
	if strings.EqualFold(c.UserID(), contract.Seller.ID) {
		encrypted = contract.BuyerPaymentDataEncrypted
	} else {
		encrypted = contract.PaymentDataEncrypted
	}
	if strings.TrimSpace(encrypted) == "" {
		return nil, errors.New("peach: counterparty payment data not present on contract")
	}
	plain, err := DecryptSymmetric(encrypted, symKey)
	if err != nil {
		return nil, fmt.Errorf("peach: decrypt counterparty payment data: %w", err)
	}
	trimmed := strings.TrimSpace(plain)
	if !json.Valid([]byte(trimmed)) {
		b, _ := json.Marshal(map[string]string{"raw": trimmed})
		return b, nil
	}
	return json.RawMessage(trimmed), nil
}

// SendDecryptedChatMessage encrypts plaintext with the contract's symmetric key
// and posts it to the contract chat.
func (c *Client) SendDecryptedChatMessage(ctx context.Context, contractID, plaintext string) error {
	contract, err := c.GetContract(ctx, contractID)
	if err != nil {
		return err
	}
	symKey, err := c.DecryptContractSymmetricKey(contract)
	if err != nil {
		return err
	}
	enc, sig, err := c.identity.SignAndEncryptSymmetric(plaintext, symKey)
	if err != nil {
		return err
	}
	return c.PostChat(ctx, contractID, enc, sig)
}

// DecryptedChatMessage is a contract chat message with plaintext decrypted.
type DecryptedChatMessage struct {
	Time     string
	From     string
	Outbound bool
	Text     string
}

// GetDecryptedChatMessages fetches and decrypts contract chat messages.
func (c *Client) GetDecryptedChatMessages(ctx context.Context, contractID string) ([]DecryptedChatMessage, error) {
	contract, err := c.GetContract(ctx, contractID)
	if err != nil {
		return nil, err
	}
	symKey, err := c.DecryptContractSymmetricKey(contract)
	if err != nil {
		return nil, err
	}
	rawMsgs, err := c.GetChat(ctx, contractID, 0)
	if err != nil {
		return nil, err
	}
	out := make([]DecryptedChatMessage, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		text := m.Message
		if dec, err := DecryptSymmetric(m.Message, symKey); err == nil {
			text = dec
		}
		out = append(out, DecryptedChatMessage{
			Time:     m.Date,
			From:     m.From,
			Outbound: strings.EqualFold(strings.TrimSpace(m.From), c.UserID()),
			Text:     text,
		})
	}
	return out, nil
}

// ---------- HTTP Transport ----------

func (c *Client) doPublic(ctx context.Context, method, path string, body, out any) error {
	return c.doRequest(ctx, method, path, "", body, out)
}

func (c *Client) doPrivate(ctx context.Context, method, path string, body, out any) error {
	tok, err := c.ensureAuthToken(ctx)
	if err != nil {
		return err
	}
	err = c.doRequest(ctx, method, path, tok, body, out)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized {
		c.clearAccessToken()
		tok, authErr := c.ensureAuthToken(ctx)
		if authErr != nil {
			return authErr
		}
		return c.doRequest(ctx, method, path, tok, body, out)
	}
	return err
}

func (c *Client) doRequest(ctx context.Context, method, path, authHeader string, body, out any) error {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("peach: marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("peach: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", c.baseURL)
	req.Header.Set("Referer", c.baseURL)
	req.Header.Set("buildNumber", c.buildNumber)
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("peach: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("peach: read response %s %s: %w", method, path, err)
	}
	if int64(len(raw)) > maxResponseBytes {
		return fmt.Errorf("peach: response from %s %s exceeds %d bytes", method, path, maxResponseBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		_ = json.Unmarshal(raw, apiErr)
		if apiErr.Code == "" && apiErr.Message == "" {
			apiErr.Message = strings.TrimSpace(string(raw))
		}
		return apiErr
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("peach: decode response %s %s: %w", method, path, err)
	}
	return nil
}

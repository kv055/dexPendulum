package hodlhodl

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"dexTakerController/internal/releaseerr"
)

const defaultBaseURL = "https://hodlhodl.com"

// Client is a REST client for the HodlHodl API v1.
// Auth uses the Authorization: Bearer <api_key> header.
type Client struct {
	baseURL string
	apiKey  string
	// signatureKey is the HodlHodl API signature key used to HMAC-sign privileged
	// requests (release_transaction, …). Distinct from the Bitcoin escrow seed used to
	// sign the release transaction itself. Empty until set via WithSignatureKey.
	signatureKey string
	// credLoader optionally reloads API + signature keys dynamically (e.g. from DB)
	// so keys added or rotated after controller boot work without a restart.
	credLoader func(context.Context) (apiKey, signatureKey string, err error)
	http       *http.Client
}

// MeResponse represents a me response.
type MeResponse struct {
	// User is the user value for the me response.
	User json.RawMessage `json:"user"`
}

// NewClient creates a new HodlHodl API client.
// baseURL should be e.g. "https://hodlhodl.com" (no trailing slash).
// Pass an empty baseURL to use the default.
func NewClient(baseURL, apiKey string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		http:    &http.Client{Timeout: 15 * time.Second},
	}
}

// WithSignatureKey sets the HodlHodl API signature key used to HMAC-sign privileged
// requests (contract release). Returns the client for chaining.
func (c *Client) WithSignatureKey(signatureKey string) *Client {
	c.signatureKey = signatureKey
	return c
}

// WithCredentialLoader attaches a dynamic credential lookup consulted on each
// request when present, falling back to the statically configured keys.
func (c *Client) WithCredentialLoader(loader func(context.Context) (apiKey, signatureKey string, err error)) *Client {
	c.credLoader = loader
	return c
}

func (c *Client) resolvedCredentials(ctx context.Context) (string, string) {
	if c.credLoader != nil {
		if apiKey, sigKey, err := c.credLoader(ctx); err == nil && strings.TrimSpace(apiKey) != "" {
			return strings.TrimSpace(apiKey), strings.TrimSpace(sigKey)
		}
	}
	return c.apiKey, c.signatureKey
}

// errorEnvelope is the common error shape returned by the HodlHodl API.
type errorEnvelope struct {
	Status           string              `json:"status"`
	ErrorCode        string              `json:"error_code,omitempty"`
	ValidationErrors map[string][]string `json:"validation_errors,omitempty"`
}

// detail flattens the envelope into a single human-readable line.
func (e errorEnvelope) detail() string {
	parts := make([]string, 0, 1+len(e.ValidationErrors))
	if e.ErrorCode != "" {
		parts = append(parts, e.ErrorCode)
	}
	fields := make([]string, 0, len(e.ValidationErrors))
	for field := range e.ValidationErrors {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		parts = append(parts, fmt.Sprintf("%s %s", field, strings.Join(e.ValidationErrors[field], ", ")))
	}
	return strings.Join(parts, ": ")
}

// readErrorDetail extracts the API error description from an error response
// body, returning "" when the body is not a recognizable error envelope.
func readErrorDetail(body io.Reader) string {
	var envelope errorEnvelope
	if err := json.NewDecoder(io.LimitReader(body, 4096)).Decode(&envelope); err != nil {
		return ""
	}
	return envelope.detail()
}

// get performs an authenticated GET and decodes the JSON response into out.
func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	if apiKey, _ := c.resolvedCredentials(ctx); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return c.do(req, path, out)
}

func (c *Client) do(req *http.Request, path string, out any) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("hodlhodl: %s %s failed: %w", req.Method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("hodlhodl: %s %s rate limited (HTTP 429)", req.Method, path)
	}
	if resp.StatusCode != http.StatusOK {
		if detail := readErrorDetail(resp.Body); detail != "" {
			return fmt.Errorf("hodlhodl: %s %s returned HTTP %d (%s)", req.Method, path, resp.StatusCode, detail)
		}
		return fmt.Errorf("hodlhodl: %s %s returned HTTP %d", req.Method, path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}

	// Decode into a raw envelope first to check the status field.
	var envelope errorEnvelope
	// We need to decode twice: once for the envelope, once for the typed response.
	// Use a json.RawMessage intermediary.
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return fmt.Errorf("hodlhodl: %s %s decode failed: %w", req.Method, path, err)
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("hodlhodl: %s %s envelope decode failed: %w", req.Method, path, err)
	}
	if envelope.Status == "error" {
		return fmt.Errorf("hodlhodl: %s %s API error: %s", req.Method, path, envelope.ErrorCode)
	}

	return json.Unmarshal(raw, out)
}

// post performs an authenticated POST with a JSON body and decodes the response into out.
func (c *Client) post(ctx context.Context, path string, body any, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return fmt.Errorf("hodlhodl: encode body: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey, _ := c.resolvedCredentials(ctx); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return c.do(req, path, out)
}

// ---------- Offers ----------

// GetOffer fetches a single offer by ID. Does not require authentication.
func (c *Client) GetOffer(ctx context.Context, offerID string) (*Offer, error) {
	var resp offerResponse
	if err := c.get(ctx, "/api/v1/offers/"+offerID, &resp); err != nil {
		return nil, err
	}
	return &resp.Offer, nil
}

// GetMyOffers lists the authenticated user's own offers.
func (c *Client) GetMyOffers(ctx context.Context) ([]Offer, error) {
	var resp offersResponse
	if err := c.get(ctx, "/api/v1/offers/my", &resp); err != nil {
		return nil, err
	}
	return resp.Offers, nil
}

// GetMe retrieves a me.
func (c *Client) GetMe(ctx context.Context) (*MeResponse, error) {
	var resp MeResponse
	if err := c.get(ctx, "/api/v1/users/me", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// serverTime returns the API server's clock read from the Date response
// header of a cheap HEAD request. Signed requests must carry a nonce within a
// tight window around the server's time, so the local clock cannot be trusted.
func (c *Client) serverTime(ctx context.Context) (time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.baseURL+"/api/v1/users/me", nil)
	if err != nil {
		return time.Time{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	return http.ParseTime(resp.Header.Get("Date"))
}

// signRequest builds the {nonce, hmac} pair HodlHodl requires on privileged requests:
// an HMAC-SHA256 of "<apiKey>:<nonce>" keyed by the given signature key. The nonce must
// sit within a tight window around the server's clock, so it is read from the server's
// Date header and back-dated slightly (whole-second precision; the server rejects nonces
// ahead of its clock).
func (c *Client) signRequest(ctx context.Context, signatureKey string) (nonce, mac string) {
	now := time.Now()
	if serverNow, err := c.serverTime(ctx); err == nil {
		now = serverNow
	}
	nonce = strconv.FormatInt(now.Add(-2*time.Second).Unix(), 10)
	h := hmac.New(sha256.New, []byte(signatureKey))
	_, _ = h.Write([]byte(c.apiKey + ":" + nonce))
	return nonce, hex.EncodeToString(h.Sum(nil))
}

// VerifySignatureKey verifies that a HodlHodl API signature key is usable.
func (c *Client) VerifySignatureKey(ctx context.Context, signatureKey string) error {
	nonce, mac := c.signRequest(ctx, signatureKey)
	body := map[string]string{"nonce": nonce, "hmac": mac}
	var resp map[string]any
	return c.post(ctx, "/api/v1/contracts/verify_signature_key", body, &resp)
}

// SearchOffers searches the public offer book with the given filters.
func (c *Client) SearchOffers(ctx context.Context, f OfferSearchFilters) ([]Offer, error) {
	path := "/api/v1/offers?"
	q := ""
	add := func(k, v string) {
		if v == "" {
			return
		}
		if q != "" {
			q += "&"
		}
		q += k + "=" + v
	}
	add("filters[side]", f.Side)
	add("filters[currency_code]", f.CurrencyCode)
	add("filters[asset_code]", f.AssetCode)
	add("filters[country]", f.Country)
	add("filters[amount]", f.Amount)
	if f.Limit > 0 {
		add("pagination[limit]", strconv.Itoa(f.Limit))
	}
	if f.Offset > 0 {
		add("pagination[offset]", strconv.Itoa(f.Offset))
	}
	var resp offersResponse
	if err := c.get(ctx, path+q, &resp); err != nil {
		return nil, err
	}
	return resp.Offers, nil
}

// ---------- Contracts ----------

// GetContract fetches a single contract by ID. Requires authentication.
func (c *Client) GetContract(ctx context.Context, contractID string) (*Contract, error) {
	var resp contractResponse
	if err := c.get(ctx, "/api/v1/contracts/"+contractID, &resp); err != nil {
		return nil, err
	}
	if contractID == "" || resp.Contract.ID != contractID {
		return nil, fmt.Errorf("hodlhodl: contract lookup returned a different identity")
	}
	return &resp.Contract, nil
}

// GetMyContracts lists the authenticated user's contracts, optionally filtered by status.
func (c *Client) GetMyContracts(ctx context.Context, status ContractStatus) ([]Contract, error) {
	path := "/api/v1/contracts/my"
	if status != "" {
		path += "?filters[status]=" + string(status)
	}
	var resp contractsResponse
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Contracts, nil
}

// CreateContract accepts an offer by creating a new contract.
// Returns the newly created contract. Value and Volume are mutually exclusive;
// empty fields are omitted so HodlHodl does not reject the payload with 422.
func (c *Client) CreateContract(ctx context.Context, p CreateContractParams) (*Contract, error) {
	contractFields := map[string]any{
		"offer_id":                           p.OfferID,
		"offer_version":                      p.OfferVersion,
		"payment_method_instruction_id":      p.PaymentMethodInstructionID,
		"payment_method_instruction_version": p.PaymentMethodInstructionVer,
	}
	if strings.TrimSpace(p.Value) != "" {
		contractFields["value"] = p.Value
	}
	if strings.TrimSpace(p.Volume) != "" {
		contractFields["volume"] = p.Volume
	}
	if p.Comment != "" {
		contractFields["comment"] = p.Comment
	}
	body := map[string]any{"contract": contractFields}
	var resp contractResponse
	if err := c.post(ctx, "/api/v1/contracts", body, &resp); err != nil {
		return nil, err
	}
	return &resp.Contract, nil
}

// ConfirmContract confirms the non-custodial escrow parameters for a pending
// contract (POST /api/v1/contracts/:id/confirm), transitioning it to depositing.
func (c *Client) ConfirmContract(ctx context.Context, contractID string) (*Contract, error) {
	_, sigKey := c.resolvedCredentials(ctx)
	var body any
	if strings.TrimSpace(sigKey) != "" {
		nonce, mac := c.signRequest(ctx, sigKey)
		body = map[string]any{"nonce": nonce, "hmac": mac}
	}
	var resp contractResponse
	if err := c.post(ctx, "/api/v1/contracts/"+contractID+"/confirm", body, &resp); err != nil {
		return nil, err
	}
	return &resp.Contract, nil
}

// ---------- Contract release (Stage 6) ----------

// GetReleaseTransaction fetches the unsigned release transaction for a contract. The
// seller signs transaction.hex locally with the per-contract escrow key, then submits it
// via SubmitReleaseTransaction. Requires authentication.
func (c *Client) GetReleaseTransaction(ctx context.Context, contractID string) (*ReleaseTransaction, error) {
	var resp releaseTransactionResponse
	if err := c.get(ctx, "/api/v1/contracts/"+contractID+"/release_transaction", &resp); err != nil {
		return nil, err
	}
	return &resp.Transaction, nil
}

// SubmitReleaseTransaction submits the seller-signed release transaction, releasing the
// escrowed BTC to the buyer. Like other privileged endpoints it carries the signature-key
// HMAC (nonce + hmac) in the body; the signature key must be set via WithSignatureKey.
func (c *Client) SubmitReleaseTransaction(ctx context.Context, contractID, signedHex string) (*Contract, error) {
	_, sigKey := c.resolvedCredentials(ctx)
	if strings.TrimSpace(sigKey) == "" {
		return nil, releaseerr.MarkNotSent(fmt.Errorf("hodlhodl: signature key not configured (WithSignatureKey); cannot release"))
	}
	nonce, mac := c.signRequest(ctx, sigKey)
	body := map[string]any{
		"nonce": nonce,
		"hmac":  mac,
		"hex":   signedHex,
	}
	var resp contractResponse
	if err := c.post(ctx, "/api/v1/contracts/"+contractID+"/release_transaction", body, &resp); err != nil {
		return nil, err
	}
	return &resp.Contract, nil
}

// ---------- Payment method instructions ----------

// GetMyPaymentMethodInstructions lists the authenticated user's saved payment
// methods (bank accounts, etc.) that can be used when accepting offers.
func (c *Client) GetMyPaymentMethodInstructions(ctx context.Context) ([]PaymentMethodInstruction, error) {
	var resp paymentMethodInstructionsResponse
	if err := c.get(ctx, "/api/v1/payment_method_instructions", &resp); err != nil {
		return nil, err
	}
	return resp.PaymentMethodInstructions, nil
}

// ListPaymentMethods returns HodlHodl's public payment method catalog. Saved
// instructions only carry a payment_method_id; this resolves it to a name.
func (c *Client) ListPaymentMethods(ctx context.Context) ([]PaymentMethod, error) {
	var resp paymentMethodsResponse
	if err := c.get(ctx, "/api/v1/payment_methods", &resp); err != nil {
		return nil, err
	}
	return resp.PaymentMethods, nil
}

// CreatePaymentMethodInstruction saves a new payout instruction on the
// authenticated account. name is only visible to us (max 40 characters);
// details is the text the buyer is shown.
func (c *Client) CreatePaymentMethodInstruction(ctx context.Context, paymentMethodID, name, details string) (*PaymentMethodInstruction, error) {
	var id any = strings.TrimSpace(paymentMethodID)
	if n, err := strconv.Atoi(strings.TrimSpace(paymentMethodID)); err == nil {
		id = n
	}
	body := map[string]any{"payment_method_instruction": map[string]any{
		"payment_method_id": id,
		"name":              name,
		"details":           details,
	}}
	var resp paymentMethodInstructionResponse
	if err := c.post(ctx, "/api/v1/payment_method_instructions", body, &resp); err != nil {
		return nil, err
	}
	if resp.PaymentMethodInstruction.ID == "" {
		return nil, fmt.Errorf("hodlhodl: create payment method instruction: response carried no id")
	}
	return &resp.PaymentMethodInstruction, nil
}

// ---------- Position taking ----------

// OfferPaymentMethodIDs returns the HodlHodl payment method ids a buy offer
// accepts. Entries without an id are ignored.
func OfferPaymentMethodIDs(offer *Offer) map[string]struct{} {
	out := map[string]struct{}{}
	if offer == nil {
		return out
	}
	for _, raw := range offer.PaymentMethods {
		var method struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &method); err == nil && strings.TrimSpace(method.ID) != "" {
			out[strings.TrimSpace(method.ID)] = struct{}{}
		}
	}
	return out
}

// CreateContractForOffer validates the live offer and payment instruction and
// creates the HodlHodl contract without blocking indefinitely on escrow address
// provisioning (which can wait for a human maker's payment password).
func (c *Client) CreateContractForOffer(ctx context.Context, offerID, fiatAmount, instructionID string) (*Offer, *Contract, error) {
	instructionID = strings.TrimSpace(instructionID)
	if instructionID == "" {
		return nil, nil, fmt.Errorf("TakeOffer: a payment method instruction must be selected")
	}
	offer, err := c.GetOffer(ctx, offerID)
	if err != nil {
		return nil, nil, fmt.Errorf("TakeOffer: fetch offer: %w", err)
	}

	pmis, err := c.GetMyPaymentMethodInstructions(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("TakeOffer: fetch payment methods: %w", err)
	}
	var pmi *PaymentMethodInstruction
	for i := range pmis {
		if pmis[i].ID == instructionID {
			pmi = &pmis[i]
			break
		}
	}
	if pmi == nil {
		return nil, nil, fmt.Errorf("TakeOffer: payment method instruction %s no longer exists on your HodlHodl account", instructionID)
	}
	if accepted := OfferPaymentMethodIDs(offer); len(accepted) > 0 {
		if _, ok := accepted[pmi.PaymentMethodID]; !ok || pmi.PaymentMethodID == "" {
			return nil, nil, fmt.Errorf("TakeOffer: offer %s does not accept the payment method of instruction %q", offer.ID, pmi.Name)
		}
	}

	contract, err := c.CreateContract(ctx, CreateContractParams{
		OfferID:                     offer.ID,
		OfferVersion:                offer.Version,
		PaymentMethodInstructionID:  pmi.ID,
		PaymentMethodInstructionVer: pmi.Version,
		Value:                       fiatAmount,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("TakeOffer: create contract: %w", err)
	}
	return offer, contract, nil
}

// TakeOffer accepts an offer by ID with a fiat amount and returns the escrow
// bitcoin address (when provisioned within a bounded 15s window) and contract.
// Callers must NOT hold global DB locks indefinitely; if escrow.address is still
// empty after the brief window, callers persist contract.ID and poll asynchronously.
func (c *Client) TakeOffer(ctx context.Context, offerID, fiatAmount, instructionID string) (escrowAddress string, contract *Contract, err error) {
	_, contract, err = c.CreateContractForOffer(ctx, offerID, fiatAmount, instructionID)
	if err != nil {
		return "", nil, err
	}

	// Brief bounded check in case the maker has automatic escrow generation;
	// avoid holding DB locks or triggering 429 rate limits on human makers.
	pollCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for contract.Escrow.Address == "" {
		select {
		case <-pollCtx.Done():
			return "", contract, nil
		case <-ticker.C:
			polled, pollErr := c.GetContract(pollCtx, contract.ID)
			if pollErr != nil {
				if pollCtx.Err() != nil {
					return "", contract, nil
				}
				return "", contract, fmt.Errorf("TakeOffer: poll contract: %w", pollErr)
			}
			contract = polled
		}
	}

	return contract.Escrow.Address, contract, nil
}

// ---------- Healthcheck helpers ----------

// IsOfferLive returns true if the offer exists and has status "active".
func (c *Client) IsOfferLive(ctx context.Context, offerID string) (bool, error) {
	offer, err := c.GetOffer(ctx, offerID)
	if err != nil {
		return false, err
	}
	return offer.Status == "active", nil
}

// IsContractCompleted returns true if the contract has reached "completed" status,
// meaning the BTC has been released to the buyer.
func (c *Client) IsContractCompleted(ctx context.Context, contractID string) (bool, error) {
	contract, err := c.GetContract(ctx, contractID)
	if err != nil {
		return false, err
	}
	return contract.Status == ContractCompleted, nil
}

// ContractHasCounterparty returns true if the contract is past the "pending" stage,
// meaning a counterparty has accepted the trade.
func (c *Client) ContractHasCounterparty(ctx context.Context, contractID string) (bool, error) {
	contract, err := c.GetContract(ctx, contractID)
	if err != nil {
		return false, err
	}
	// Any status beyond "pending" means someone took the offer.
	return contract.Status != ContractPending, nil
}

// ContractIsPaid returns true if the buyer has marked the contract as paid
// (fiat sent), so the seller knows to check their bank account.
func (c *Client) ContractIsPaid(ctx context.Context, contractID string) (bool, error) {
	contract, err := c.GetContract(ctx, contractID)
	if err != nil {
		return false, err
	}
	return contract.Status == ContractPaid || contract.Status == ContractCompleted, nil
}

// ChatMessage is one HodlHodl contract chat message.
type ChatMessage struct {
	Text      string `json:"text"`
	Author    string `json:"author"`
	FromAdmin bool   `json:"from_admin"`
	SentAt    string `json:"sent_at"`
}

type chatMessagesResponse struct {
	Status       string        `json:"status"`
	ChatMessages []ChatMessage `json:"chat_messages"`
}

// GetContractMessages lists chat messages for a contract (GET /api/v1/contracts/:id/chat_messages).
func (c *Client) GetContractMessages(ctx context.Context, contractID string) ([]ChatMessage, error) {
	if strings.TrimSpace(contractID) == "" {
		return nil, fmt.Errorf("hodlhodl: contract ID is required")
	}
	var resp chatMessagesResponse
	if err := c.get(ctx, "/api/v1/contracts/"+contractID+"/chat_messages", &resp); err != nil {
		return nil, err
	}
	return resp.ChatMessages, nil
}

// SendContractMessage posts a chat message to a contract. HodlHodl documents GET only;
// POST is attempted against the symmetric path and may require a future API revision.
func (c *Client) SendContractMessage(ctx context.Context, contractID, text string) error {
	if strings.TrimSpace(contractID) == "" {
		return fmt.Errorf("hodlhodl: contract ID is required")
	}
	body := map[string]any{"text": strings.TrimSpace(text)}
	var resp chatMessagesResponse
	if err := c.post(ctx, "/api/v1/contracts/"+contractID+"/chat_messages", body, &resp); err != nil {
		return err
	}
	return nil
}

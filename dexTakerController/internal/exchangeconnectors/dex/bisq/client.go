package bisq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"commons/bisqpb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	defaultHost             = "localhost:9998"
	defaultCurrencyCode     = "EUR"
	defaultTakerFeeCurrency = "BTC"
)

// Client represents a client.
type Client struct {
	host     string
	password string

	conn      *grpc.ClientConn
	connErr   error
	once      sync.Once
	quoteMu   sync.Mutex
	nextQuote time.Time
}

// Offer is a normalized DEX offer used by this package.
type Offer struct {
	// ID identifies the offer.
	ID string
	// Direction is the direction value for the offer.
	Direction string
	// Price is the price value used by the offer.
	Price string
	// AmountSats is the amount in satoshis.
	AmountSats uint64
	// MinAmountSats is the amount in satoshis.
	MinAmountSats uint64
	// Volume is the volume value for the offer.
	Volume string
	// MinVolume is the min volume value for the offer.
	MinVolume string
	// PaymentAccountID is the count associated with the offer.
	PaymentAccountID string
	// PaymentMethodID is the payment method id value for the offer.
	PaymentMethodID string
	// PaymentMethodShortName is the payment method short name value for the offer.
	PaymentMethodShortName string
	// State is the state value for the offer.
	State string
	// IsActivated reports whether the offer condition is true.
	IsActivated bool
	// IsMyOffer reports whether the offer condition is true.
	IsMyOffer bool
}

// PaymentAccount represents a payment account.
type PaymentAccount struct {
	// ID identifies the payment account.
	ID string
	// AccountName is the count associated with the payment account.
	AccountName string
	// PaymentMethodID is the payment method id value for the payment account.
	PaymentMethodID string
	// TradeCurrency names the asset or network for the payment account.
	TradeCurrency string
}

// PaymentMethod is one fiat payment method advertised by the Bisq daemon.
type PaymentMethod struct {
	ID             string
	MaxTradePeriod int64
	MaxTradeLimit  int64
}

// Trade represents a trade.
type Trade struct {
	// TradeID is the trade id value for the trade.
	TradeID string
	// OfferID is the offer id value for the trade.
	OfferID string
	// Role is the role value for the trade.
	Role string
	// State is the state value for the trade.
	State string
	// Phase is the phase value for the trade.
	Phase string
	// TradePrice is the price value used by the trade.
	TradePrice string
	// TradeVolume is the trade volume value for the trade.
	TradeVolume string
	// TradeAmountSats is the amount in satoshis.
	TradeAmountSats uint64
	// IsPaymentStartedMessageSent reports whether the BTC buyer marked fiat payment as sent.
	IsPaymentStartedMessageSent bool
	// IsPaymentReceivedMessageSent reports whether the BTC seller confirmed fiat receipt.
	IsPaymentReceivedMessageSent bool
	// IsPayoutPublished reports whether the Bisq payout transaction was published.
	IsPayoutPublished bool
	// IsCompleted reports whether the trade condition is true.
	IsCompleted bool
	// HasFailed reports whether the trade condition is true.
	HasFailed bool
	// ErrorMessage carries a human-readable message for the trade.
	ErrorMessage string
	// DepositTxID is the deposit tx id value for the trade.
	DepositTxID string
	// PayoutTxID is the payout tx id value for the trade.
	PayoutTxID string
	// ContractAsJSON is the full bisq trade contract serialized as JSON. It carries both
	// parties' payment-account payloads (makerPaymentAccountPayload / takerPaymentAccountPayload)
	// once the trade is taken, and is the source for GetCounterpartyPayment. Empty before the
	// contract is formed.
	ContractAsJSON string
	// CreatedAt records the relevant time for the trade.
	CreatedAt time.Time
	// TradePeriodState is the daemon's Trade.TradePeriodState name (FIRST_HALF,
	// SECOND_HALF, TRADE_PERIOD_OVER). Once over, either peer may open mediation.
	TradePeriodState string
	// ClosingStatus is "Pending" for open trades and the closed-trade label otherwise.
	ClosingStatus string
	// DisputeState is the daemon's Trade.DisputeState name (NO_DISPUTE,
	// MEDIATION_REQUESTED, REFUND_REQUESTED, ...). Stock Bisq does not expose it;
	// dexUnifiedApi/bisq-patches/trade-dispute-state.patch adds field 34. Empty
	// when the daemon predates that patch.
	DisputeState string
}

// AddressBalance is a normalized funding address from the bisq wallet.
type AddressBalance struct {
	// Address is the on-chain BTC address.
	Address string
	// BalanceSats is the confirmed balance in satoshis.
	BalanceSats int64
	// NumConfirmations is the confirmation count of the most recent deposit.
	NumConfirmations int64
	// IsAddressUnused reports whether the address has never received funds.
	IsAddressUnused bool
}

// BtcBalance is the bisq wallet's BTC balance summary, in satoshis. Reserved funds
// back open offers; locked funds are tied up in pending trade security deposits.
type BtcBalance struct {
	AvailableSats      uint64
	ReservedSats       uint64
	TotalAvailableSats uint64
	LockedSats         uint64
}

// BsqBalance is the bisq wallet's BSQ balance summary, in satoshis (BSQ is a colored coin).
type BsqBalance struct {
	AvailableConfirmedSats uint64
	UnverifiedSats         uint64
	UnconfirmedChangeSats  uint64
	LockedForVotingSats    uint64
	LockupBondsSats        uint64
	UnlockingBondsSats     uint64
}

// WalletBalances is the GetBalances reply for one currency code.
type WalletBalances struct {
	BTC *BtcBalance
	BSQ *BsqBalance
}

// NetworkStatus reports the Bisq daemon's live P2P, Bitcoin chain, and DAO sync
// state from the patched Wallets.GetNetworkStatus RPC.
type NetworkStatus struct {
	P2PPeers               int32
	P2PBootstrapped        bool
	P2PLastMessageAgeMs    int64
	BTCPeers               int32
	BTCChainHeight         int32
	BTCChainSynced         bool
	DAOStateReadyAndInSync bool
}

const maxP2PMessageAge = 15 * time.Minute

// GetNetworkStatus queries the patched Wallets.GetNetworkStatus RPC.
func (c *Client) GetNetworkStatus(ctx context.Context) (*NetworkStatus, error) {
	resp, err := c.wallets().GetNetworkStatus(ctx, &bisqpb.GetNetworkStatusRequest{})
	if err != nil {
		return nil, err
	}
	return &NetworkStatus{
		P2PPeers:               resp.GetP2PPeers(),
		P2PBootstrapped:        resp.GetP2PBootstrapped(),
		P2PLastMessageAgeMs:    resp.GetP2PLastMessageAgeMs(),
		BTCPeers:               resp.GetBtcPeers(),
		BTCChainHeight:         resp.GetBtcChainHeight(),
		BTCChainSynced:         resp.GetBtcChainSynced(),
		DAOStateReadyAndInSync: resp.GetDaoStateReadyAndInSync(),
	}, nil
}

// RequireNetworkReady verifies the Bisq daemon is bootstrapped on P2P with
// live peers, synced to the Bitcoin chain, and DAO-synced before moving funds.
func (c *Client) RequireNetworkReady(ctx context.Context) error {
	st, err := c.GetNetworkStatus(ctx)
	if err != nil {
		return fmt.Errorf("bisq network status check failed: %w", err)
	}
	if !st.P2PBootstrapped {
		return errors.New("bisq daemon is not P2P bootstrapped")
	}
	if st.P2PPeers < 1 {
		return errors.New("bisq daemon has 0 P2P peers")
	}
	if st.P2PLastMessageAgeMs > maxP2PMessageAge.Milliseconds() {
		return fmt.Errorf("bisq P2P network appears stale (last message %ds ago)", st.P2PLastMessageAgeMs/1000)
	}
	if !st.BTCChainSynced || st.BTCChainHeight <= 0 {
		return fmt.Errorf("bisq Bitcoin wallet is not synced (height=%d)", st.BTCChainHeight)
	}
	if !st.DAOStateReadyAndInSync {
		return errors.New("bisq DAO state is not ready and in sync")
	}
	return nil
}

// WalletTransaction is a normalized bisq wallet bitcoin transaction summary.
type WalletTransaction struct {
	// TxID is the bitcoin transaction id.
	TxID string
	// InputSumSats and OutputSumSats are the sums of the transaction's values in satoshis.
	InputSumSats  uint64
	OutputSumSats uint64
	// FeeSats is the miner fee in satoshis.
	FeeSats uint64
	// SizeBytes is the transaction size in bytes.
	SizeBytes int64
	// IsPending reports whether the transaction has no confirmation yet.
	IsPending bool
	// Memo is an optional note attached to the transaction (e.g. by SendBtc).
	Memo string
}

// TakeOfferParams represents a take offer params.
type TakeOfferParams struct {
	// PaymentAccountID is the Bisq daemon payment-account id used to take the offer.
	PaymentAccountID string
	// TakerFeeCurrencyCode names the asset or network for the take offer params.
	TakerFeeCurrencyCode string
	// AmountSats is the amount in satoshis.
	AmountSats uint64
}

// QuoteTakeOfferParams is the input to the patched QuoteTakeOffer RPC.
type QuoteTakeOfferParams struct {
	PaymentAccountID     string
	TakerFeeCurrencyCode string
	AmountSats           uint64
}

// GuardedTakeOfferParams is the input to the patched GuardedTakeOffer RPC.
type GuardedTakeOfferParams struct {
	PaymentAccountID     string
	TakerFeeCurrencyCode string
	AmountSats           uint64
	MaxWalletDebitSats   uint64
	MinVolumeAsLong      int64
	DeadlineAt           time.Time
}

// TakeOfferQuote is the daemon's live seller-funding and volume calculation.
type TakeOfferQuote struct {
	OfferID                  string
	PaymentAccountID         string
	PaymentMethodID          string
	CurrencyCode             string
	Price                    string
	IsBuyOffer               bool
	TradeAmountSats          uint64
	SecurityDepositSats      uint64
	TakerFeeSats             uint64
	IsCurrencyForTakerFeeBtc bool
	MiningFeeSats            uint64
	TotalToPaySats           uint64
	FundsNeededForTradeSats  uint64
	MissingSats              uint64
	IsBtcWalletFunded        bool
	Volume                   string
	VolumeAsLong             int64
}

// CreatePositionParams represents a create position params.
type CreatePositionParams struct {
	// CurrencyCode names the asset or network for the create position params.
	CurrencyCode string
	// Direction is the direction value for the create position params.
	Direction string
	// Price is the price value used by the create position params.
	Price string
	// UseMarketBasedPrice is the price value used by the create position params.
	UseMarketBasedPrice bool
	// MarketPriceMarginPct is a percentage value.
	MarketPriceMarginPct float64
	// AmountSats is the amount in satoshis.
	AmountSats uint64
	// MinAmountSats is the amount in satoshis.
	MinAmountSats uint64
	// BuyerSecurityDepositPct is a percentage value.
	BuyerSecurityDepositPct float64
	// TriggerPrice is the price value used by the create position params.
	TriggerPrice string
	// PaymentAccountID is the count associated with the create position params.
	PaymentAccountID string
	// MakerFeeCurrencyCode names the asset or network for the create position params.
	MakerFeeCurrencyCode string
}

// NewClient creates a client.
func NewClient(host, password string) *Client {
	if host == "" {
		host = defaultHost
	}
	return &Client{host: host, password: password}
}

// GetMyOffers retrieves a my offers.
func (c *Client) GetMyOffers(ctx context.Context, direction, currencyCode string) ([]Offer, error) {
	if currencyCode == "" {
		currencyCode = defaultCurrencyCode
	}

	resp, err := c.offers().GetMyOffers(ctx, &bisqpb.GetMyOffersRequest{Direction: direction, CurrencyCode: currencyCode})
	if err != nil {
		return nil, err
	}

	out := make([]Offer, 0, len(resp.GetOffers()))
	for _, o := range resp.GetOffers() {
		out = append(out, offerFromProto(o))
	}
	return out, nil
}

// GetPaymentAccounts retrieves a payment accounts.
func (c *Client) GetPaymentAccounts(ctx context.Context) ([]PaymentAccount, error) {
	resp, err := c.paymentAccounts().GetPaymentAccounts(ctx, &bisqpb.GetPaymentAccountsRequest{})
	if err != nil {
		return nil, err
	}

	out := make([]PaymentAccount, 0, len(resp.GetPaymentAccounts()))
	for _, a := range resp.GetPaymentAccounts() {
		out = append(out, paymentAccountFromProto(a))
	}
	return out, nil
}

// GetPaymentMethods returns the fiat payment methods supported by the connected daemon.
func (c *Client) GetPaymentMethods(ctx context.Context) ([]PaymentMethod, error) {
	resp, err := c.paymentAccounts().GetPaymentMethods(ctx, &bisqpb.GetPaymentMethodsRequest{})
	if err != nil {
		return nil, err
	}

	out := make([]PaymentMethod, 0, len(resp.GetPaymentMethods()))
	for _, m := range resp.GetPaymentMethods() {
		out = append(out, PaymentMethod{ID: m.GetId(), MaxTradePeriod: m.GetMaxTradePeriod(), MaxTradeLimit: m.GetMaxTradeLimit()})
	}
	return out, nil
}

// GetPaymentAccountForm retrieves the daemon-generated JSON template for a fiat method.
func (c *Client) GetPaymentAccountForm(ctx context.Context, paymentMethodID string) (string, error) {
	if strings.TrimSpace(paymentMethodID) == "" {
		return "", errors.New("bisq: payment method ID is required")
	}
	resp, err := c.paymentAccounts().GetPaymentAccountForm(ctx, &bisqpb.GetPaymentAccountFormRequest{PaymentMethodId: paymentMethodID})
	if err != nil {
		return "", err
	}
	form := resp.GetPaymentAccountFormJson()
	if strings.TrimSpace(form) == "" {
		return "", errors.New("bisq: payment account form is empty")
	}
	return form, nil
}

// CreatePaymentAccount creates a fiat account from a daemon-compatible JSON form.
func (c *Client) CreatePaymentAccount(ctx context.Context, paymentAccountForm string) (*PaymentAccount, error) {
	if strings.TrimSpace(paymentAccountForm) == "" {
		return nil, errors.New("bisq: payment account form is required")
	}
	resp, err := c.paymentAccounts().CreatePaymentAccount(ctx, &bisqpb.CreatePaymentAccountRequest{PaymentAccountForm: paymentAccountForm})
	if err != nil {
		return nil, err
	}
	if resp.GetPaymentAccount() == nil {
		return nil, errors.New("bisq: create payment account returned no account")
	}
	account := paymentAccountFromProto(resp.GetPaymentAccount())
	return &account, nil
}

// Version returns the Bisq daemon release reported by its gRPC API.
func (c *Client) Version(ctx context.Context) (string, error) {
	resp, err := bisqpb.NewGetVersionClient(lazyConn{c}).GetVersion(ctx, &bisqpb.GetVersionRequest{})
	if err != nil {
		return "", err
	}
	return resp.GetVersion(), nil
}

// SepaAccountParams carries the discrete fields needed to create a SEPA payment account on
// the bisq daemon. Bisq derives the trade currency (EUR) and accepted SEPA countries itself.
type SepaAccountParams struct {
	// AccountName is the human-readable label for the payment account.
	AccountName string
	// HolderName is the bank account holder's full name.
	HolderName string
	// IBAN is the account IBAN.
	IBAN string
	// BIC is the bank BIC/SWIFT code.
	BIC string
	// CountryCode is the ISO 3166-1 alpha-2 country of the bank (e.g. "DE").
	CountryCode string
}

// CreateSepaPaymentAccount registers a SEPA payment account in the bisq daemon's profile and
// returns the created account. It relies on the dexPendulum bisq source patch: the stock
// CreatePaymentAccount(json) path cannot round-trip SEPA (its acceptedCountryCodes collection
// is mishandled by the form parser), so the daemon builds the SepaAccount from these discrete
// fields instead. Bisq rate-limits this to one call per minute.
func (c *Client) CreateSepaPaymentAccount(ctx context.Context, params SepaAccountParams) (*PaymentAccount, error) {
	resp, err := c.paymentAccounts().CreateSepaPaymentAccount(ctx, &bisqpb.CreateSepaPaymentAccountRequest{
		AccountName: params.AccountName,
		HolderName:  params.HolderName,
		Iban:        params.IBAN,
		Bic:         params.BIC,
		CountryCode: params.CountryCode,
	})
	if err != nil {
		return nil, err
	}
	if resp.GetPaymentAccount() == nil {
		return nil, errors.New("bisq: create SEPA payment account returned no account")
	}
	account := paymentAccountFromProto(resp.GetPaymentAccount())
	return &account, nil
}

// DeletePaymentAccount removes a saved payment account from the bisq daemon's profile by id.
// It relies on the dexPendulum bisq source patch (the stock gRPC API has no delete).
func (c *Client) DeletePaymentAccount(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("bisq: payment account ID is required")
	}
	_, err := c.paymentAccounts().DeletePaymentAccount(ctx, &bisqpb.DeletePaymentAccountRequest{PaymentAccountId: id})
	return err
}

// TakeOffer accepts an existing DEX offer. PaymentAccountID is required; the
// connector never selects accounts[0] on the caller's behalf.
func (c *Client) TakeOffer(ctx context.Context, offerID string, params TakeOfferParams) (*Trade, error) {
	if offerID == "" {
		return nil, errors.New("bisq: offer ID is required")
	}
	if strings.TrimSpace(params.PaymentAccountID) == "" {
		return nil, errors.New("bisq: payment_account_id is required")
	}
	if params.TakerFeeCurrencyCode == "" {
		params.TakerFeeCurrencyCode = defaultTakerFeeCurrency
	}

	resp, err := c.trades().TakeOffer(ctx, &bisqpb.TakeOfferRequest{
		OfferId:              offerID,
		PaymentAccountId:     params.PaymentAccountID,
		TakerFeeCurrencyCode: params.TakerFeeCurrencyCode,
		Amount:               params.AmountSats,
	})
	if err != nil {
		return nil, err
	}
	return tradeFromTakeReply(resp)
}

// QuoteTakeOffer asks the patched daemon for the live seller-funding requirement
// without reserving the offer or broadcasting transactions.
func (c *Client) QuoteTakeOffer(ctx context.Context, offerID string, params QuoteTakeOfferParams) (*TakeOfferQuote, error) {
	if strings.TrimSpace(offerID) == "" {
		return nil, errors.New("bisq: offer ID is required")
	}
	if strings.TrimSpace(params.PaymentAccountID) == "" {
		return nil, errors.New("bisq: payment_account_id is required")
	}
	if params.TakerFeeCurrencyCode == "" {
		params.TakerFeeCurrencyCode = defaultTakerFeeCurrency
	}
	// Failed requests count against the daemon's one-call/second limit too.
	// Never issue a dummy quote as a capability probe ahead of a real quote.
	if err := c.waitQuoteTurn(ctx); err != nil {
		return nil, err
	}
	resp, err := c.trades().QuoteTakeOffer(ctx, &bisqpb.QuoteTakeOfferRequest{
		OfferId:              offerID,
		PaymentAccountId:     params.PaymentAccountID,
		TakerFeeCurrencyCode: params.TakerFeeCurrencyCode,
		Amount:               params.AmountSats,
	})
	if err != nil {
		return nil, err
	}
	return &TakeOfferQuote{
		OfferID:                  resp.GetOfferId(),
		PaymentAccountID:         resp.GetPaymentAccountId(),
		PaymentMethodID:          resp.GetPaymentMethodId(),
		CurrencyCode:             resp.GetCurrencyCode(),
		Price:                    resp.GetPrice(),
		IsBuyOffer:               resp.GetIsBuyOffer(),
		TradeAmountSats:          resp.GetTradeAmountSats(),
		SecurityDepositSats:      resp.GetSecurityDepositSats(),
		TakerFeeSats:             resp.GetTakerFeeSats(),
		IsCurrencyForTakerFeeBtc: resp.GetIsCurrencyForTakerFeeBtc(),
		MiningFeeSats:            resp.GetMiningFeeSats(),
		TotalToPaySats:           resp.GetTotalToPaySats(),
		FundsNeededForTradeSats:  resp.GetFundsNeededForTradeSats(),
		MissingSats:              resp.GetMissingSats(),
		IsBtcWalletFunded:        resp.GetIsBtcWalletFunded(),
		Volume:                   resp.GetVolume(),
		VolumeAsLong:             resp.GetVolumeAsLong(),
	}, nil
}

func (c *Client) waitQuoteTurn(ctx context.Context) error {
	c.quoteMu.Lock()
	start := time.Now()
	if c.nextQuote.After(start) {
		start = c.nextQuote
	}
	c.nextQuote = start.Add(1100 * time.Millisecond)
	c.quoteMu.Unlock()
	timer := time.NewTimer(time.Until(start))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

// GuardedTakeOffer takes the offer only when the daemon's live calculation still
// matches the confirmed trade amount and spending limits.
func (c *Client) GuardedTakeOffer(ctx context.Context, offerID string, params GuardedTakeOfferParams) (*Trade, error) {
	if params.AmountSats == 0 || params.MaxWalletDebitSats == 0 || params.MinVolumeAsLong <= 0 || !time.Now().Before(params.DeadlineAt) {
		return nil, errors.New("bisq: positive limits and a future execution deadline are required")
	}
	if err := c.RequireGuardVersion(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(offerID) == "" {
		return nil, errors.New("bisq: offer ID is required")
	}
	if strings.TrimSpace(params.PaymentAccountID) == "" {
		return nil, errors.New("bisq: payment_account_id is required")
	}
	if params.TakerFeeCurrencyCode == "" {
		params.TakerFeeCurrencyCode = defaultTakerFeeCurrency
	}
	resp, err := c.trades().GuardedTakeOffer(ctx, &bisqpb.GuardedTakeOfferRequest{
		OfferId:              offerID,
		PaymentAccountId:     params.PaymentAccountID,
		TakerFeeCurrencyCode: params.TakerFeeCurrencyCode,
		Amount:               params.AmountSats,
		MaxWalletDebitSats:   params.MaxWalletDebitSats,
		MinVolumeAsLong:      params.MinVolumeAsLong,
		DeadlineEpochMillis:  params.DeadlineAt.UnixMilli(),
	})
	if err != nil {
		return nil, err
	}
	return tradeFromTakeReply(resp)
}

// RequireGuardVersion uses a side-effect-free RPC, not a dummy quote. Old
// daemons ignore unknown protobuf fields, so method presence alone is unsafe.
func (c *Client) RequireGuardVersion(ctx context.Context) error {
	resp, err := c.trades().GetTakeCapabilities(ctx, &bisqpb.GetTakeCapabilitiesRequest{})
	if err != nil {
		return err
	}
	if resp.GetGuardVersion() != 2 {
		return errors.New("bisq: daemon does not support guarded take version 2")
	}
	return nil
}

func tradeFromTakeReply(resp *bisqpb.TakeOfferReply) (*Trade, error) {
	if resp.GetTrade() == nil {
		if reason := takeFailureReason(resp.GetFailureReason()); reason != "" {
			return nil, fmt.Errorf("bisq: take offer failed: %s", reason)
		}
		return nil, errors.New("bisq: take offer returned no trade")
	}
	trade := tradeFromProto(resp.GetTrade())
	return &trade, nil
}

func takeFailureReason(reason *bisqpb.AvailabilityResultWithDescription) string {
	if desc := strings.TrimSpace(reason.GetDescription()); desc != "" {
		return desc
	}
	if code := reason.GetAvailabilityResult(); code != 0 {
		return fmt.Sprintf("availability_result=%d", code)
	}
	return ""
}

// RPCUnimplemented reports whether err is a gRPC Unimplemented status.
func RPCUnimplemented(err error) bool {
	return status.Code(err) == codes.Unimplemented
}

// FiatAmountFromVolumeAsLong converts Bisq's 4-decimal fiat Monetary value to a
// major-unit amount (EUR 500.00 is stored as 5_000_000).
func FiatAmountFromVolumeAsLong(volumeAsLong int64) float64 {
	if volumeAsLong <= 0 {
		return 0
	}
	return math.Round(float64(volumeAsLong)/100) / 100
}

// GetOpenPositions retrieves an open positions.
func (c *Client) GetOpenPositions(ctx context.Context) ([]Trade, error) {
	resp, err := c.trades().GetTrades(ctx, &bisqpb.GetTradesRequest{Category: bisqpb.GetTradesRequest_OPEN})
	if err != nil {
		return nil, err
	}

	out := make([]Trade, 0, len(resp.GetTrades()))
	for _, t := range resp.GetTrades() {
		out = append(out, tradeFromProto(t))
	}
	return out, nil
}

// FindTradeByOfferID resolves an ambiguous take only against open trades.
// Historical and failed trades must never authorize a replacement purchase.
func (c *Client) FindTradeByOfferID(ctx context.Context, offerID string) (*Trade, error) {
	offerID = strings.TrimSpace(offerID)
	if offerID == "" {
		return nil, errors.New("bisq: offer ID is required")
	}
	trades, err := c.GetOpenPositions(ctx)
	if err != nil {
		return nil, err
	}
	var found *Trade
	for i := range trades {
		if strings.TrimSpace(trades[i].OfferID) == offerID {
			if found != nil {
				return nil, errors.New("bisq: multiple open trades for offer")
			}
			found = &trades[i]
		}
	}
	return found, nil
}

// GetPosition retrieves a position.
func (c *Client) GetPosition(ctx context.Context, tradeID string) (*Trade, error) {
	if tradeID == "" {
		return nil, errors.New("bisq: trade ID is required")
	}

	resp, err := c.trades().GetTrade(ctx, &bisqpb.GetTradeRequest{TradeId: tradeID})
	if err != nil {
		return nil, err
	}
	if resp.GetTrade() == nil {
		return nil, fmt.Errorf("bisq: trade %s not found", tradeID)
	}
	trade := tradeFromProto(resp.GetTrade())
	return &trade, nil
}

// ConfirmPaymentReceived tells the bisq daemon that the buyer's fiat payment has arrived,
// which triggers it to sign and broadcast the multisig payout — releasing the BTC to the
// buyer. This is the bisq Stage-6 release for the direct route: the daemon holds the keys,
// so no local signing is required. The reply is empty; callers read the resulting
// payout_tx_id via GetPosition.
func (c *Client) ConfirmPaymentReceived(ctx context.Context, tradeID string) error {
	if tradeID == "" {
		return errors.New("bisq: trade ID is required")
	}
	_, err := c.trades().ConfirmPaymentReceived(ctx, &bisqpb.ConfirmPaymentReceivedRequest{TradeId: tradeID})
	return err
}

// WithdrawFunds sends the completed trade's proceeds (the seller security
// deposit in a bid/taker trade) to an external Bitcoin address. Bisq owns the
// exact spend amount and subtracts its miner fee internally.
func (c *Client) WithdrawFunds(ctx context.Context, tradeID, address, memo string) error {
	if strings.TrimSpace(tradeID) == "" {
		return errors.New("bisq: trade ID is required")
	}
	if strings.TrimSpace(address) == "" {
		return errors.New("bisq: withdrawal address is required")
	}
	_, err := c.trades().WithdrawFunds(ctx, &bisqpb.WithdrawFundsRequest{TradeId: tradeID, Address: address, Memo: memo})
	return err
}

// TransactionByMemo finds a wallet transaction written by WithdrawFunds. A
// stable memo provides the idempotency receipt that the Bisq RPC itself omits.
func (c *Client) TransactionByMemo(ctx context.Context, memo string) (*WalletTransaction, error) {
	memo = strings.TrimSpace(memo)
	if memo == "" {
		return nil, errors.New("bisq: transaction memo is required")
	}
	txs, err := c.GetTransactions(ctx)
	if err != nil {
		return nil, err
	}
	for i := range txs {
		if strings.TrimSpace(txs[i].Memo) == memo {
			return &txs[i], nil
		}
	}
	return nil, nil
}

// GetCounterpartyPayment returns the maker's (our counterparty's) payment-account payload
// for a taken trade, read from the trade contract. Bisq is the "structured" style: the daemon
// exposes both parties' payment accounts inside contract_as_json once the trade is taken — no
// chat needed. We are always the taker, so the counterparty is the maker
// (makerPaymentAccountPayload). Missing, empty, or null payloads are pending — never treated
// as usable payment details.
func (c *Client) GetCounterpartyPayment(ctx context.Context, tradeID string) (json.RawMessage, error) {
	trade, err := c.GetPosition(ctx, tradeID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(trade.ContractAsJSON) == "" {
		return nil, fmt.Errorf("bisq: trade %s has no contract yet", tradeID)
	}
	return makerPaymentFromContract(trade.ContractAsJSON)
}

// makerPaymentFromContract extracts the maker's payment-account payload from a bisq trade
// contract JSON. We are always the taker, so the counterparty is the maker. Missing, empty,
// or JSON-null payloads are pending rather than a successful result.
func makerPaymentFromContract(contractJSON string) (json.RawMessage, error) {
	contractJSON = strings.TrimSpace(contractJSON)
	if contractJSON == "" {
		return nil, fmt.Errorf("bisq: empty contract json")
	}
	var contract map[string]json.RawMessage
	if err := json.Unmarshal([]byte(contractJSON), &contract); err != nil {
		return nil, fmt.Errorf("bisq: parse contract json: %w", err)
	}
	payload, ok := contract["makerPaymentAccountPayload"]
	if !ok {
		return nil, fmt.Errorf("bisq: maker payment payload is pending")
	}
	trimmed := bytesTrimSpace(payload)
	if len(trimmed) == 0 || string(trimmed) == "null" || string(trimmed) == "{}" {
		return nil, fmt.Errorf("bisq: maker payment payload is pending")
	}
	return json.RawMessage(payload), nil
}

func bytesTrimSpace(raw json.RawMessage) []byte {
	return []byte(strings.TrimSpace(string(raw)))
}

// CreatePosition creates a position.
func (c *Client) CreatePosition(ctx context.Context, params CreatePositionParams) (*Offer, error) {
	if params.CurrencyCode == "" {
		params.CurrencyCode = defaultCurrencyCode
	}
	if params.MakerFeeCurrencyCode == "" {
		params.MakerFeeCurrencyCode = defaultTakerFeeCurrency
	}
	if params.PaymentAccountID == "" {
		accounts, err := c.GetPaymentAccounts(ctx)
		if err != nil {
			return nil, fmt.Errorf("bisq: get payment accounts: %w", err)
		}
		if len(accounts) == 0 {
			return nil, errors.New("bisq: no payment accounts configured")
		}
		params.PaymentAccountID = accounts[0].ID
	}

	resp, err := c.offers().CreateOffer(ctx, &bisqpb.CreateOfferRequest{
		CurrencyCode:            params.CurrencyCode,
		Direction:               params.Direction,
		Price:                   params.Price,
		UseMarketBasedPrice:     params.UseMarketBasedPrice,
		MarketPriceMarginPct:    params.MarketPriceMarginPct,
		Amount:                  params.AmountSats,
		MinAmount:               params.MinAmountSats,
		BuyerSecurityDepositPct: params.BuyerSecurityDepositPct,
		TriggerPrice:            params.TriggerPrice,
		PaymentAccountId:        params.PaymentAccountID,
		MakerFeeCurrencyCode:    params.MakerFeeCurrencyCode,
	})
	if err != nil {
		return nil, err
	}
	if resp.GetOffer() == nil {
		return nil, errors.New("bisq: create offer returned no offer")
	}
	offer := offerFromProto(resp.GetOffer())
	return &offer, nil
}

// GetFundingAddresses returns the bisq wallet's BTC funding addresses with balances.
// Bisq keeps at least one unused funding address available at all times.
func (c *Client) GetFundingAddresses(ctx context.Context) ([]AddressBalance, error) {
	resp, err := c.wallets().GetFundingAddresses(ctx, &bisqpb.GetFundingAddressesRequest{})
	if err != nil {
		return nil, err
	}

	out := make([]AddressBalance, 0, len(resp.GetAddressBalanceInfo()))
	for _, a := range resp.GetAddressBalanceInfo() {
		out = append(out, AddressBalance{
			Address:          a.GetAddress(),
			BalanceSats:      a.GetBalance(),
			NumConfirmations: a.GetNumConfirmations(),
			IsAddressUnused:  a.GetIsAddressUnused(),
		})
	}
	return out, nil
}

// FundingAddress returns a BTC address to fund the bisq wallet, preferring an unused
// one (so a fresh CEX withdrawal lands on a clean address). Automated execution must
// not call this to substitute an operator-designated destination.
func (c *Client) FundingAddress(ctx context.Context) (string, error) {
	addrs, err := c.GetFundingAddresses(ctx)
	if err != nil {
		return "", err
	}
	for _, a := range addrs {
		if a.IsAddressUnused && a.Address != "" {
			return a.Address, nil
		}
	}
	for _, a := range addrs {
		if a.Address != "" {
			return a.Address, nil
		}
	}
	return "", errors.New("bisq: no funding address available")
}

// RequireFundingAddress verifies that address currently belongs to the configured
// daemon wallet. Automated execution uses this instead of picking an unused address.
func (c *Client) RequireFundingAddress(ctx context.Context, address string) error {
	address = strings.TrimSpace(address)
	if address == "" {
		return errors.New("bisq: funding address is required")
	}
	addrs, err := c.GetFundingAddresses(ctx)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if strings.EqualFold(strings.TrimSpace(a.Address), address) {
			return nil
		}
	}
	return fmt.Errorf("bisq: funding address %s is not in the daemon wallet", address)
}

// FundingAddressConfirmedSats returns the Bisq daemon wallet's observed confirmed
// satoshi balance on address (0 when the wallet has not yet synced confirmations).
func (c *Client) FundingAddressConfirmedSats(ctx context.Context, address string) (int64, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return 0, errors.New("bisq: funding address is required")
	}
	addrs, err := c.GetFundingAddresses(ctx)
	if err != nil {
		return 0, err
	}
	for _, a := range addrs {
		if strings.EqualFold(strings.TrimSpace(a.Address), address) {
			if a.NumConfirmations < 1 || a.BalanceSats <= 0 {
				return 0, nil
			}
			return a.BalanceSats, nil
		}
	}
	return 0, fmt.Errorf("bisq: funding address %s is not in the daemon wallet", address)
}

// GetBalances returns the bisq wallet's balance summary for currencyCode ("BTC" or "BSQ").
// The wallet must be unlocked (see UnlockWallet) when it is encrypted.
func (c *Client) GetBalances(ctx context.Context, currencyCode string) (*WalletBalances, error) {
	resp, err := c.wallets().GetBalances(ctx, &bisqpb.GetBalancesRequest{CurrencyCode: currencyCode})
	if err != nil {
		return nil, err
	}
	if resp.GetBalances() == nil {
		return nil, errors.New("bisq: get balances returned no balance info")
	}
	out := &WalletBalances{}
	if btc := resp.GetBalances().GetBtc(); btc != nil {
		out.BTC = &BtcBalance{
			AvailableSats:      btc.GetAvailableBalance(),
			ReservedSats:       btc.GetReservedBalance(),
			TotalAvailableSats: btc.GetTotalAvailableBalance(),
			LockedSats:         btc.GetLockedBalance(),
		}
	}
	if bsq := resp.GetBalances().GetBsq(); bsq != nil {
		out.BSQ = &BsqBalance{
			AvailableConfirmedSats: bsq.GetAvailableConfirmedBalance(),
			UnverifiedSats:         bsq.GetUnverifiedBalance(),
			UnconfirmedChangeSats:  bsq.GetUnconfirmedChangeBalance(),
			LockedForVotingSats:    bsq.GetLockedForVotingBalance(),
			LockupBondsSats:        bsq.GetLockupBondsBalance(),
			UnlockingBondsSats:     bsq.GetUnlockingBondsBalance(),
		}
	}
	return out, nil
}

// GetTransactions returns the bisq wallet's known bitcoin transaction summaries.
// The wallet must be unlocked (see UnlockWallet) when it is encrypted.
func (c *Client) GetTransactions(ctx context.Context) ([]WalletTransaction, error) {
	resp, err := c.wallets().GetTransactions(ctx, &bisqpb.GetTransactionsRequest{})
	if err != nil {
		return nil, err
	}

	out := make([]WalletTransaction, 0, len(resp.GetTxInfo()))
	for _, tx := range resp.GetTxInfo() {
		out = append(out, walletTransactionFromProto(tx))
	}
	return out, nil
}

// SendBtc withdraws amountBTC (decimal BTC string, e.g. "0.00500000") to address and
// returns the resulting transaction summary. txFeeRate (sats/byte) and memo are optional.
// The wallet must be unlocked (see UnlockWallet) when it is encrypted.
func (c *Client) SendBtc(ctx context.Context, address, amountBTC, txFeeRate, memo string) (*WalletTransaction, error) {
	resp, err := c.wallets().SendBtc(ctx, &bisqpb.SendBtcRequest{Address: address, Amount: amountBTC, TxFeeRate: txFeeRate, Memo: memo})
	if err != nil {
		return nil, err
	}
	if resp.GetTxInfo() == nil {
		return nil, errors.New("bisq: send btc returned no transaction")
	}
	tx := walletTransactionFromProto(resp.GetTxInfo())
	return &tx, nil
}

// UnlockWallet unlocks an encrypted bisq wallet for timeoutSeconds so wallet-sensitive
// RPCs (GetBalances, SendBtc, …) can run. No-op on unencrypted wallets.
func (c *Client) UnlockWallet(ctx context.Context, password string, timeoutSeconds uint64) error {
	_, err := c.wallets().UnlockWallet(ctx, &bisqpb.UnlockWalletRequest{Password: password, Timeout: timeoutSeconds})
	return err
}

// RemoveWalletPassword permanently decrypts an encrypted bisq wallet. The wallet must
// be unlocked or the password must match the current encryption password.
func (c *Client) RemoveWalletPassword(ctx context.Context, password string) error {
	_, err := c.wallets().RemoveWalletPassword(ctx, &bisqpb.RemoveWalletPasswordRequest{Password: password})
	return err
}

// EnsureWalletUnencrypted permanently removes wallet encryption if the
// supplied password unlocks it. Call only with explicit operator consent.
func (c *Client) EnsureWalletUnencrypted(ctx context.Context, password string) (bool, error) {
	err := c.UnlockWallet(ctx, password, 10)
	if err == nil {
		if err := c.RemoveWalletPassword(ctx, password); err != nil {
			return false, fmt.Errorf("remove wallet password: %w", err)
		}
		return true, nil
	}
	if strings.Contains(err.Error(), "wallet is not encrypted") {
		return false, nil
	}
	return false, err
}

func walletTransactionFromProto(tx *bisqpb.TxInfo) WalletTransaction {
	return WalletTransaction{
		TxID:          tx.GetTxId(),
		InputSumSats:  tx.GetInputSum(),
		OutputSumSats: tx.GetOutputSum(),
		FeeSats:       tx.GetFee(),
		SizeBytes:     int64(tx.GetSize()),
		IsPending:     tx.GetIsPending(),
		Memo:          tx.GetMemo(),
	}
}

func (c *Client) offers() bisqpb.OffersClient { return bisqpb.NewOffersClient(lazyConn{c}) }
func (c *Client) paymentAccounts() bisqpb.PaymentAccountsClient {
	return bisqpb.NewPaymentAccountsClient(lazyConn{c})
}
func (c *Client) trades() bisqpb.TradesClient   { return bisqpb.NewTradesClient(lazyConn{c}) }
func (c *Client) wallets() bisqpb.WalletsClient { return bisqpb.NewWalletsClient(lazyConn{c}) }

// lazyConn lets the generated clients run on a Client: it dials on first use and
// names the failed RPC in the error.
type lazyConn struct{ c *Client }

// Invoke performs a unary RPC.
func (l lazyConn) Invoke(ctx context.Context, method string, req, resp any, opts ...grpc.CallOption) error {
	conn, err := l.c.connection()
	if err != nil {
		return err
	}
	if err := conn.Invoke(ctx, method, req, resp, opts...); err != nil {
		return fmt.Errorf("bisq: %s failed: %w", method, err)
	}
	return nil
}

// NewStream is required by grpc.ClientConnInterface; the RPCs used here are all unary.
func (lazyConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("bisq: streaming RPCs are not supported")
}

func (c *Client) connection() (*grpc.ClientConn, error) {
	c.once.Do(func() {
		c.conn, c.connErr = grpc.NewClient(
			c.host,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithPerRPCCredentials(bisqCreds{password: c.password}),
		)
	})
	return c.conn, c.connErr
}

type bisqCreds struct{ password string }

// GetRequestMetadata retrieves a request metadata.
func (c bisqCreds) GetRequestMetadata(_ context.Context, _ ...string) (map[string]string, error) {
	return map[string]string{"password": c.password}, nil
}

// RequireTransportSecurity reports whether the credentials require transport security.
func (c bisqCreds) RequireTransportSecurity() bool { return false }

func offerFromProto(o *bisqpb.OfferInfo) Offer {
	return Offer{
		ID:                     o.GetId(),
		Direction:              o.GetDirection(),
		Price:                  o.GetPrice(),
		AmountSats:             o.GetAmount(),
		MinAmountSats:          o.GetMinAmount(),
		Volume:                 o.GetVolume(),
		MinVolume:              o.GetMinVolume(),
		PaymentAccountID:       o.GetPaymentAccountId(),
		PaymentMethodID:        o.GetPaymentMethodId(),
		PaymentMethodShortName: o.GetPaymentMethodShortName(),
		State:                  o.GetState(),
		IsActivated:            o.GetIsActivated(),
		IsMyOffer:              o.GetIsMyOffer(),
	}
}

func paymentAccountFromProto(a *bisqpb.PaymentAccount) PaymentAccount {
	return PaymentAccount{
		ID:              a.GetId(),
		AccountName:     a.GetAccountName(),
		PaymentMethodID: a.GetPaymentMethod().GetId(),
		TradeCurrency:   a.GetSelectedTradeCurrency().GetCode(),
	}
}

func tradeFromProto(t *bisqpb.TradeInfo) Trade {
	out := Trade{
		TradeID:                      t.GetTradeId(),
		OfferID:                      t.GetOffer().GetId(),
		Role:                         t.GetRole(),
		State:                        t.GetState(),
		Phase:                        t.GetPhase(),
		TradePrice:                   t.GetTradePrice(),
		TradeVolume:                  t.GetTradeVolume(),
		TradeAmountSats:              t.GetTradeAmountAsLong(),
		IsPaymentStartedMessageSent:  t.GetIsPaymentStartedMessageSent(),
		IsPaymentReceivedMessageSent: t.GetIsPaymentReceivedMessageSent(),
		IsPayoutPublished:            t.GetIsPayoutPublished(),
		IsCompleted:                  t.GetIsCompleted(),
		HasFailed:                    t.GetHasFailed(),
		ErrorMessage:                 t.GetErrorMessage(),
		DepositTxID:                  t.GetDepositTxId(),
		PayoutTxID:                   t.GetPayoutTxId(),
		ContractAsJSON:               t.GetContractAsJson(),
		TradePeriodState:             t.GetTradePeriodState(),
		ClosingStatus:                t.GetClosingStatus(),
		DisputeState:                 t.GetDisputeState(),
	}
	if ms := t.GetDate(); ms > 0 {
		out.CreatedAt = time.UnixMilli(int64(ms)).UTC()
	}
	return out
}

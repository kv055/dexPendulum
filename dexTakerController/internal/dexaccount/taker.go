package dexaccount

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"commons/peach"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/bisq2"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl/escrow"
	"dexTakerController/internal/exchangeconnectors/dex/mostro"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
)

const (
	depositPollInterval = 3 * time.Second
	depositPollTimeout  = 2 * time.Minute

	// DepositRecheckInterval is how long to wait after ErrDepositPending. HodlHodl
	// asks for one contract lookup every 1-3 minutes and limits faster callers.
	DepositRecheckInterval = time.Minute
	// hodlConfirmWindow is how long the buyer may take to confirm a new contract.
	// The sale price is fixed by then, so the trade must not wait forever.
	hodlConfirmWindow  = 10 * time.Minute
	defaultSatPerVbyte = 2
)

// LNDRelay sends on-chain BTC, pays a lightning invoice, and reads the confirmed
// balance of a single hub address (to detect an incoming CEX withdrawal).
type LNDRelay interface {
	SendOnChain(ctx context.Context, toAddress string, amountSat, satPerVbyte int64) (string, error)
	PayInvoice(ctx context.Context, paymentRequest string, feeLimitSat int64) (paymentHash string, err error)
	ConfirmedBalanceForAddress(ctx context.Context, address string) (int64, error)
}

// Taker accepts DEX offers and resolves per-offer deposit destinations.
type Taker struct {
	repo            *db.TransactionRepository
	bisq            *bisq.Client
	bisq2           *bisq2.Client
	hodlhodl        *hodlhodl.Client
	robosats        *robosats.Client
	robosatsExec    *robosats.Coordinator
	mostro          MostroTaker
	peach           *peach.Client
	peachFactory    PeachFactory
	peachPayout     PeachPayoutInfoLoader
	peachReturnAddr PeachReturnAddressFunc
	hhEscrow        HodlHodlEscrowConfig

	hodlReadMu sync.Mutex
	hodlReads  map[string]time.Time // last deposit lookup per HodlHodl contract
}

type MostroTaker interface {
	Take(context.Context, mostro.TakeRequest) (*mostro.TakeResult, error)
	Ready() error
	Check(context.Context, mostro.TakeRequest) error
}

// NewTaker creates a Taker backed by configured DEX clients.
func NewTaker(
	repo *db.TransactionRepository,
	bisqClient *bisq.Client,
	hodlhodlClient *hodlhodl.Client,
	robosatsClient *robosats.Client,
	mostroClient MostroTaker,
) *Taker {
	return &Taker{
		repo:     repo,
		bisq:     bisqClient,
		hodlhodl: hodlhodlClient,
		robosats: robosatsClient,
		mostro:   mostroClient,
	}
}

// WithHodlHodlEscrow attaches the escrow secrets used to verify a deposit
// address before it is funded.
func (t *Taker) WithHodlHodlEscrow(cfg HodlHodlEscrowConfig) *Taker {
	t.hhEscrow = cfg
	return t
}

// WithBisq2 attaches the Bisq Easy REST client used to take bids and resolve
// the buyer's bitcoinPaymentData.
func (t *Taker) WithBisq2(client *bisq2.Client) *Taker {
	t.bisq2 = client
	return t
}

func (t *Taker) WithRoboSats(c *robosats.Coordinator) *Taker {
	if t != nil {
		t.robosatsExec = c
	}
	return t
}

// WithPeach attaches a static Peach Bitcoin API client (convenient for tests).
func (t *Taker) WithPeach(client *peach.Client) *Taker {
	if t != nil {
		t.peach = client
	}
	return t
}

// WithPeachFactory attaches a hot-reloading Peach Bitcoin client factory.
func (t *Taker) WithPeachFactory(factory PeachFactory) *Taker {
	if t != nil {
		t.peachFactory = factory
	}
	return t
}

// WithPeachPayoutLoader overrides the local payout-account loader for Peach (used in tests).
func (t *Taker) WithPeachPayoutLoader(loader PeachPayoutInfoLoader) *Taker {
	if t != nil {
		t.peachPayout = loader
	}
	return t
}

// WithPeachReturnAddress attaches the on-chain return-address source for Peach Escrow V4 refunds.
func (t *Taker) WithPeachReturnAddress(fn PeachReturnAddressFunc) *Taker {
	if t != nil {
		t.peachReturnAddr = fn
	}
	return t
}

// OfferInput identifies an offer to take.
type OfferInput struct {
	Settlement         string `json:",omitempty"`
	Exchange           string
	OfferID            string
	FiatAmount         float64
	BTCAmount          float64
	RequestID          uint64
	VenueNodePubKey    string
	ProtocolVersion    int
	SourceEventID      string
	FiatCurrency       string
	PaymentMethod      string
	MaxPaymentSat      int64
	MaxBondSat         int64
	RoutingFeeSat      int64
	CoordinatorID      string
	CredentialID       int64
	QuoteID            string
	BondFeeSat         int64
	EscrowFeeSat       int64
	NativeTerms        *robosats.NativeTerms
	PaymentAccountID   string
	MaxWalletDebitSats uint64
	MinVolumeAsLong    int64
}

// TakeResult is the outcome of TakeOffer plus optional deposit destination.
type TakeResult struct {
	Execution      map[string]any
	DepositAddress string
	LNInvoice      string
}

// Take accepts the offer on the given DEX and returns execution metadata.
func (t *Taker) Take(ctx context.Context, in OfferInput) (*TakeResult, error) {
	offerID := strings.TrimSpace(in.OfferID)
	if offerID == "" {
		return nil, fmt.Errorf("dexaccount: offer_id is required")
	}

	switch db.DexPlatformFromSlug(in.Exchange) {
	case db.DexHodlHodl:
		return t.takeHodlHodl(ctx, in)
	case db.DexBisq:
		return nil, fmt.Errorf("bisq: direct legacy take is removed; execute Bisq v1 trades through bisqexec")
	case db.DexBisq2:
		return t.takeBisq2(ctx, in)
	case db.DexRoboSats:
		return t.takeRoboSats(ctx, in)
	case db.DexMostro:
		return t.takeMostro(ctx, in)
	case db.DexPeachBitcoin:
		return t.takePeach(ctx, in)
	default:
		return nil, fmt.Errorf("dexaccount: unsupported exchange %q", in.Exchange)
	}
}

func (t *Taker) MostroReady() error {
	if t.mostro == nil {
		return fmt.Errorf("mostro client is not configured")
	}
	return t.mostro.Ready()
}
func (t *Taker) CheckMostro(ctx context.Context, in OfferInput) error {
	if err := t.MostroReady(); err != nil {
		return err
	}
	if math.IsNaN(in.FiatAmount) || math.IsInf(in.FiatAmount, 0) || in.FiatAmount <= 0 || in.FiatAmount >= float64(math.MaxInt64) || math.Trunc(in.FiatAmount) != in.FiatAmount {
		return fmt.Errorf("mostro: fiat amount must be a positive integer")
	}
	return t.mostro.Check(ctx, mostro.TakeRequest{RequestID: 1, Node: in.VenueNodePubKey, OrderID: in.OfferID, SourceEventID: in.SourceEventID, Protocol: in.ProtocolVersion, FiatAmount: int64(in.FiatAmount), FiatCurrency: in.FiatCurrency, PaymentMethod: in.PaymentMethod, MaxEscrowSat: in.MaxPaymentSat, MaxBondSat: in.MaxBondSat, RoutingFeeSat: in.RoutingFeeSat})
}
func (t *Taker) takeMostro(ctx context.Context, in OfferInput) (*TakeResult, error) {
	if err := t.MostroReady(); err != nil {
		return nil, err
	}
	if math.IsNaN(in.FiatAmount) || math.IsInf(in.FiatAmount, 0) || in.FiatAmount <= 0 || in.FiatAmount >= float64(math.MaxInt64) || math.Trunc(in.FiatAmount) != in.FiatAmount {
		return nil, fmt.Errorf("mostro: selected fiat amount must be a positive integer")
	}
	result, err := t.mostro.Take(ctx, mostro.TakeRequest{RequestID: in.RequestID, Node: in.VenueNodePubKey, OrderID: in.OfferID, SourceEventID: in.SourceEventID, Protocol: in.ProtocolVersion, FiatAmount: int64(in.FiatAmount), FiatCurrency: in.FiatCurrency, PaymentMethod: in.PaymentMethod, MaxEscrowSat: in.MaxPaymentSat, MaxBondSat: in.MaxBondSat, RoutingFeeSat: in.RoutingFeeSat})
	if err != nil {
		return nil, err
	}
	if result == nil || !result.Funded {
		return nil, fmt.Errorf("mostro: escrow acceptance has not been confirmed")
	}
	return &TakeResult{Execution: map[string]any{"exchange": "mostro", "offer_id": in.OfferID, "request_id": in.RequestID, "mostro_session_id": result.SessionID, "mostro_trade_ref": fmt.Sprintf("%s:%s:%d", in.VenueNodePubKey, in.OfferID, in.RequestID), "mostro_funded": true, "payment_hash": result.PaymentHash, "amount_sat": result.AmountSat, "venue_node_pubkey": in.VenueNodePubKey}}, nil
}

// ResolveDeposit polls non-direct venue APIs until an on-chain address or LN
// invoice is available. Bisq is pre-funded through its integrated wallet and
// therefore has no per-trade destination to resolve.
func (t *Taker) ResolveDeposit(ctx context.Context, exchange string, execution map[string]any) (address, invoice string, err error) {
	if db.DexPlatformFromSlug(exchange) == db.DexMostro {
		return "", "", fmt.Errorf("mostro: funding must be reconciled by the Mostro coordinator")
	}
	if execution != nil && execution["robosats_funded"] == true {
		return "", "", nil
	}
	if execution == nil {
		return "", "", fmt.Errorf("dexaccount: execution payload is required")
	}
	platform := db.DexPlatformFromSlug(exchange)
	switch platform {
	case db.DexBisq:
		return "", "", nil
	case db.DexHodlHodl:
		return t.pollHodlHodlDeposit(ctx, execution)
	case db.DexPeachBitcoin:
		return t.pollPeachDeposit(ctx, execution)
	case db.DexBisq2:
		return t.pollBisq2Deposit(ctx, execution)
	}
	if addr := StringField(execution, "escrow_address"); addr != "" {
		return addr, "", nil
	}
	if addr := StringField(execution, "deposit_address"); addr != "" {
		return addr, "", nil
	}
	if inv := StringField(execution, "invoice"); inv != "" {
		return "", inv, nil
	}
	if platform != db.DexRoboSats {
		return "", "", nil
	}

	deadline := time.Now().Add(depositPollTimeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}

		address, invoice, err = t.pollRoboSatsDeposit(ctx, execution)
		if err != nil {
			return "", "", err
		}
		if address != "" || invoice != "" {
			return address, invoice, nil
		}

		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(depositPollInterval):
		}
	}
	return "", "", fmt.Errorf("dexaccount: deposit destination not available for %s after %s", exchange, depositPollTimeout)
}

// ErrDepositPending indicates a venue contract exists (e.g. a HodlHodl contract
// the buyer has not confirmed) and may not be funded yet; callers should ask
// again after DepositRecheckInterval instead of parking the trade. The venue
// returns a different error once waiting no longer makes sense.
var ErrDepositPending = errors.New("dexaccount: deposit destination pending venue provisioning")

// Seller-side trades may improve in price. Never increase a signed-off
// debit or fund more than a five percent change without a fresh quote.
func validHodlVolume(sats, approved int64) bool {
	return sats > 0 && sats <= approved && sats >= approved-approved/20
}

func validateHodlContract(in OfferInput, contract *hodlhodl.Contract) error {
	if contract == nil || strings.TrimSpace(contract.ID) == "" {
		return fmt.Errorf("hodlhodl: missing contract identity")
	}
	btc, btcErr := strconv.ParseFloat(contract.Volume, 64)
	fiat, fiatErr := strconv.ParseFloat(contract.Value, 64)
	volume := BTCToSats(btc)
	if contract.OfferID != strings.TrimSpace(in.OfferID) || !strings.EqualFold(contract.YourRole, "seller") ||
		!strings.EqualFold(contract.AssetCode, "BTC") || !strings.EqualFold(contract.CurrencyCode, in.FiatCurrency) ||
		(contract.Status != hodlhodl.ContractPending && contract.Status != hodlhodl.ContractDepositing) ||
		btcErr != nil || fiatErr != nil || !(btc > 0 && fiat > 0 && in.FiatAmount > 0 && in.BTCAmount > 0) || math.IsInf(fiat, 0) || math.IsInf(btc, 0) ||
		math.Abs(fiat-in.FiatAmount) > 1e-9 || math.Abs(btc*1e8-float64(volume)) > 1e-6 || !validHodlVolume(volume, BTCToSats(in.BTCAmount)) {
		return fmt.Errorf("hodlhodl: contract %s (status %s) does not match the confirmed sale. Check the contract before funding", contract.ID, contract.Status)
	}
	return nil
}

func (t *Taker) pollHodlHodlDeposit(ctx context.Context, execution map[string]any) (string, string, error) {
	if t.hodlhodl == nil {
		return "", "", fmt.Errorf("hodlhodl client is not configured")
	}
	contractID := StringField(execution, "contract_id")
	if contractID == "" {
		return "", "", fmt.Errorf("hodlhodl: contract_id missing from execution")
	}
	var in OfferInput
	raw, err := json.Marshal(execution["hodl_sale"])
	if err != nil || json.Unmarshal(raw, &in) != nil || in.OfferID == "" || in.OfferID != StringField(execution, "offer_id") {
		return "", "", fmt.Errorf("hodlhodl: missing approved sale")
	}
	if !t.hodlReadDue(contractID) {
		return "", "", ErrDepositPending
	}
	contract, err := t.hodlhodl.GetContract(ctx, contractID)
	switch {
	case errors.Is(err, hodlhodl.ErrUnavailable):
		log.Printf("hodlhodl: contract %s: %v; asking again later", contractID, err)
		err = ErrDepositPending
	case err != nil:
		err = fmt.Errorf("hodlhodl: get contract %s: %w", contractID, err)
	default:
		contract, err = t.fundableHodlContract(ctx, in, contractID, contract)
	}
	if errors.Is(err, ErrDepositPending) {
		// Without a readable start the wait would have no end, so stop then too.
		takenAt, timeErr := time.Parse(time.RFC3339, StringField(execution, "taken_at"))
		if timeErr != nil || time.Since(takenAt) >= hodlConfirmWindow {
			return "", "", fmt.Errorf("hodlhodl: contract %s was not ready for the deposit within %s, usually because the buyer did not confirm it. Nothing was deposited. Cancel the contract on HodlHodl or finish it there", contractID, hodlConfirmWindow)
		}
	}
	if err != nil {
		return "", "", err
	}
	if previous := StringField(execution, "escrow_address"); previous != "" && contract.Escrow.Address != previous {
		return "", "", fmt.Errorf("hodlhodl: escrow changed")
	}
	execution["escrow_address"] = contract.Escrow.Address
	execution["status"] = string(contract.Status)
	if vol, err := strconv.ParseFloat(contract.Volume, 64); err == nil && vol > 0 {
		execution["volume"] = contract.Volume
		execution["volume_sat"] = BTCToSats(vol)
	}
	return contract.Escrow.Address, "", nil
}

// hodlReadDue reports whether a contract may be looked up again, and if so counts
// the lookup. It leaves some slack, so that a caller who waits exactly
// DepositRecheckInterval is never turned away.
func (t *Taker) hodlReadDue(contractID string) bool {
	t.hodlReadMu.Lock()
	defer t.hodlReadMu.Unlock()
	if time.Since(t.hodlReads[contractID]) < DepositRecheckInterval-5*time.Second {
		return false
	}
	if t.hodlReads == nil {
		t.hodlReads = map[string]time.Time{}
	}
	t.hodlReads[contractID] = time.Now()
	return true
}

// Never derive a payment from an unconfirmed or changed contract.
func (t *Taker) fundableHodlContract(ctx context.Context, in OfferInput, id string, c *hodlhodl.Contract) (*hodlhodl.Contract, error) {
	if err := validateHodlContract(in, c); err != nil {
		return nil, err
	}
	if c.ID != id {
		return nil, fmt.Errorf("hodlhodl: contract identity changed")
	}
	if strings.TrimSpace(c.Escrow.Address) == "" {
		return nil, ErrDepositPending
	}
	// Both sides confirm. After ours the contract stays pending until the buyer
	// has confirmed too, which can take minutes. Never confirm a second time.
	if c.Status == hodlhodl.ContractPending && !c.Escrow.YouConfirmed {
		confirmed, err := t.hodlhodl.ConfirmContract(ctx, id)
		if err != nil {
			// A lost response can hide a successful confirmation. Read
			// the original contract once and never trust the pending address.
			current, lookupErr := t.hodlhodl.GetContract(ctx, id)
			if errors.Is(lookupErr, hodlhodl.ErrUnavailable) {
				return nil, ErrDepositPending
			}
			if lookupErr != nil {
				return nil, fmt.Errorf("hodlhodl: confirm contract %s: %w; lookup: %w", id, err, lookupErr)
			}
			recorded := current.Status != hodlhodl.ContractPending || current.Escrow.YouConfirmed
			if !recorded && !errors.Is(err, hodlhodl.ErrUnavailable) {
				return nil, fmt.Errorf("hodlhodl: confirm contract %s: %w", id, err)
			}
			confirmed = current
		}
		if err = validateHodlContract(in, confirmed); err != nil {
			return nil, err
		}
		if confirmed.ID != id || confirmed.Escrow.Address != c.Escrow.Address {
			return nil, fmt.Errorf("hodlhodl: confirmation changed contract or escrow")
		}
		c = confirmed
	}
	if c.Status != hodlhodl.ContractDepositing {
		return nil, ErrDepositPending
	}
	if err := t.verifyHodlEscrow(c); err != nil {
		return nil, err
	}
	return c, nil
}

// verifyHodlEscrow proves from the witness script that our key can spend from the
// deposit address, as HodlHodl's API documentation requires before a deposit.
// Without it, a wrong address in one API answer would be funded.
func (t *Taker) verifyHodlEscrow(c *hodlhodl.Contract) error {
	if strings.TrimSpace(c.Escrow.WitnessScript) == "" {
		return ErrDepositPending
	}
	script, err := hex.DecodeString(strings.TrimSpace(c.Escrow.WitnessScript))
	if err != nil {
		return fmt.Errorf("hodlhodl: decode escrow witness script: %w", err)
	}
	key, err := t.hhEscrow.contractKey(c.Escrow.Index)
	if err != nil {
		return fmt.Errorf("hodlhodl: verify escrow of contract %s: %w", c.ID, err)
	}
	if err := escrow.VerifyAddress(c.Escrow.Address, script, key); err != nil {
		return fmt.Errorf("hodlhodl: contract %s has an escrow we cannot spend from. Do not fund it: %w", c.ID, err)
	}
	return nil
}

// HodlFundingSats applies the same contract limit in both funding paths.
func HodlFundingSats(execution map[string]any, approved int64) (int64, error) {
	v, err := strconv.ParseFloat(StringField(execution, "volume_sat"), 64)
	if err != nil || v != math.Trunc(v) || !validHodlVolume(int64(v), approved) {
		return 0, fmt.Errorf("hodlhodl: missing or out-of-budget final contract volume")
	}
	return int64(v), nil
}

func (t *Taker) takeHodlHodl(ctx context.Context, in OfferInput) (*TakeResult, error) {
	offerID, fiatAmount, paymentMethod := strings.TrimSpace(in.OfferID), in.FiatAmount, in.PaymentMethod
	if t.hodlhodl == nil {
		return nil, fmt.Errorf("hodlhodl client is not configured")
	}
	if t.repo == nil {
		return nil, fmt.Errorf("hodlhodl: database is not configured")
	}
	// The buyer pays into whatever instruction we send, and the fiat controller
	// only watches the account linked to this payment method. Never guess.
	mapping, err := t.repo.GetHodlHodlInstructionMapping(ctx, paymentMethod)
	if err != nil {
		return nil, err
	}
	if mapping == nil {
		return nil, fmt.Errorf("hodlhodl: no HodlHodl payment instruction is connected to %q; connect one under Trading Accounts → payment method → DEX connections", paymentMethod)
	}
	// Pre-check live offer price before creating a contract so adverse price
	// movement never creates an orphaned live contract.
	if liveOffer, err := t.hodlhodl.GetOffer(ctx, offerID); err == nil && liveOffer != nil && in.BTCAmount > 0 && fiatAmount > 0 {
		if livePrice, pErr := strconv.ParseFloat(liveOffer.Price, 64); pErr == nil && livePrice > 0 {
			liveBTC := fiatAmount / livePrice
			if !validHodlVolume(BTCToSats(liveBTC), BTCToSats(in.BTCAmount)) {
				return nil, fmt.Errorf("hodlhodl: live offer %s requires %.8f BTC outside approved %.8f BTC sale", offerID, liveBTC, in.BTCAmount)
			}
		}
	}
	fiatStr := strconv.FormatFloat(fiatAmount, 'f', 2, 64)
	contract, err := t.hodlhodl.CreateContractForOffer(ctx, offerID, fiatStr, mapping.HodlHodlInstructionID)
	if err != nil {
		return nil, err
	}
	if err := validateHodlContract(in, contract); err != nil {
		return nil, err
	}
	// Return the contract unconfirmed and without a deposit address. The caller
	// saves it first; ResolveDeposit then confirms it and waits for the buyer. A
	// failure in between can no longer lose track of the contract.
	exec := map[string]any{
		"exchange":                      "hodlhodl",
		"contract_id":                   contract.ID,
		"offer_id":                      offerID,
		"fiat_amount":                   fiatStr,
		"taken_at":                      time.Now().UTC().Format(time.RFC3339),
		"payment_method_instruction_id": mapping.HodlHodlInstructionID,
		"hodl_sale":                     OfferInput{OfferID: offerID, BTCAmount: in.BTCAmount, FiatAmount: in.FiatAmount, FiatCurrency: in.FiatCurrency},
		"status":                        string(contract.Status),
		"value":                         contract.Value,
		"volume":                        contract.Volume,
		"contract":                      contract,
	}
	if vol, err := strconv.ParseFloat(contract.Volume, 64); err == nil && vol > 0 {
		exec["volume_sat"] = BTCToSats(vol)
	}
	return &TakeResult{Execution: exec}, nil
}

func (t *Taker) takeBisq2(ctx context.Context, in OfferInput) (*TakeResult, error) {
	if t.bisq2 == nil {
		return nil, fmt.Errorf("bisq2 client is not configured")
	}
	quoteUnits := bisq2.QuoteAmountUnits(in.FiatAmount)
	baseSats := BTCToSats(in.BTCAmount)
	if quoteUnits <= 0 {
		return nil, fmt.Errorf("bisq2: fiat amount is required to take an offer")
	}
	if baseSats <= 0 {
		return nil, fmt.Errorf("bisq2: btc amount is required to take an offer")
	}

	offer, err := t.bisq2.GetOffer(ctx, in.FiatCurrency, in.OfferID)
	if err != nil {
		return nil, err
	}
	bitcoinMethod := bisq2.PickBitcoinRail(offer.BitcoinRails)
	if in.Settlement != "" && !(in.Settlement == "onchain_hub" && bitcoinMethod == bisq2.BitcoinRailMainChain) &&
		!(in.Settlement == "onchain_swap" && bitcoinMethod == bisq2.BitcoinRailLN) {
		return nil, fmt.Errorf("bisq2: offer has no compatible payment method for %s", in.Settlement)
	}
	fiatMethod := bisq2.MatchFiatRail(in.PaymentMethod, offer.FiatRails)
	if fiatMethod == "" || bisq2.FiatRailName(in.PaymentMethod) != bisq2.FiatRailName(fiatMethod) {
		return nil, fmt.Errorf("bisq2: no fiat payment method selected for offer %s", in.OfferID)
	}

	taken, err := t.bisq2.TakeOffer(ctx, in.OfferID, bisq2.TakeOfferParams{
		BaseSideAmount:       baseSats,
		QuoteSideAmount:      quoteUnits,
		BitcoinPaymentMethod: bitcoinMethod,
		FiatPaymentMethod:    fiatMethod,
	})
	if err != nil {
		return nil, err
	}

	if accountData := t.bisq2PaymentAccountData(ctx, in.PaymentMethod, in.FiatCurrency); accountData != "" {
		if err := t.bisq2.SendSellerPaymentAccount(ctx, taken.TradeID, accountData); err != nil {
			log.Printf("dexaccount: bisq2 send seller payment account for trade %s: %v", taken.TradeID, err)
		}
	}

	return &TakeResult{
		Execution: map[string]any{
			"exchange":               "bisq2",
			"offer_id":               in.OfferID,
			"trade_id":               taken.TradeID,
			"requested_sats":         baseSats,
			"quote_side_amount":      quoteUnits,
			"bitcoin_payment_method": taken.BitcoinPaymentMethod,
			"fiat_payment_method":    taken.FiatPaymentMethod,
		},
	}, nil
}

func (t *Taker) bisq2PaymentAccountData(ctx context.Context, paymentMethod, currency string) string {
	if t.repo == nil {
		return ""
	}
	vars, err := t.repo.GetChatTemplateVariables(ctx, paymentMethod, currency)
	if err != nil {
		log.Printf("dexaccount: bisq2 payment account variables: %v", err)
		return ""
	}
	return formatBisq2PaymentAccount(paymentMethod, vars)
}

func formatBisq2PaymentAccount(method string, vars map[string]string) string {
	if vars == nil {
		vars = map[string]string{}
	}
	var b strings.Builder
	if method = strings.TrimSpace(method); method != "" {
		b.WriteString(method)
	}
	writeLine := func(label, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(label)
		b.WriteString(": ")
		b.WriteString(value)
	}
	writeLine("Account holder", vars["owner_name"])
	if details := strings.TrimSpace(vars["details_encrypted"]); details != "" && details != "{}" && details != "null" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(details)
	}
	writeLine("Email", vars["email"])
	writeLine("Phone", vars["phone"])
	writeLine("Payment tag", vars["payment_tag"])
	return strings.TrimSpace(b.String())
}

func (t *Taker) pollBisq2Deposit(ctx context.Context, execution map[string]any) (string, string, error) {
	if t.bisq2 == nil {
		return "", "", fmt.Errorf("bisq2 client is not configured")
	}
	tradeID := StringField(execution, "trade_id")
	if tradeID == "" {
		return "", "", fmt.Errorf("bisq2: trade_id missing from execution")
	}
	data, err := t.bisq2.WaitForBitcoinPaymentData(ctx, tradeID, bisq2.DepositPollTimeout)
	if err != nil {
		return "", "", err
	}
	addr, invoice := bisq2.ClassifyBitcoinPaymentData(data)
	if addr == "" && invoice == "" {
		return "", "", fmt.Errorf("bisq2: bitcoin payment data for trade %s is empty", tradeID)
	}
	return addr, invoice, nil
}

// ReportBtcSent notifies a venue that we have sent the BTC leg. Bisq Easy needs
// SELLER_CONFIRM_BTC_SENT with the on-chain txid (or LN proof).
func (t *Taker) ReportBtcSent(ctx context.Context, exchange, tradeID, proof string) error {
	if db.DexPlatformFromSlug(exchange) != db.DexBisq2 {
		return nil
	}
	if t.bisq2 == nil {
		return fmt.Errorf("bisq2 client is not configured")
	}
	if err := t.bisq2.ConfirmBtcSent(ctx, tradeID, proof); err != nil {
		return fmt.Errorf("bisq2: confirm btc sent: %w", err)
	}
	return nil
}

func (t *Taker) CheckRoboSats(ctx context.Context, in OfferInput) error {
	if t.robosatsExec == nil {
		return fmt.Errorf("robosats: execution coordinator is not configured")
	}
	if t.repo != nil && in.RequestID > 0 {
		if session, err := t.repo.LoadRoboSatsSession(ctx, in.RequestID); err != nil {
			return err
		} else if session != nil {
			return t.robosatsExec.CheckBound(ctx, session)
		}
	}
	fiat := strconv.FormatFloat(in.FiatAmount, 'f', -1, 64)
	if math.Trunc(in.FiatAmount) == in.FiatAmount {
		fiat = strconv.FormatFloat(in.FiatAmount, 'f', 0, 64)
	}
	if in.CredentialID == 0 {
		id, _, err := t.latestRoboSatsCredential(ctx)
		if err != nil {
			return err
		}
		in.CredentialID = id
	}
	return t.robosatsExec.Check(ctx, robosats.TakeRequest{
		RequestID: in.RequestID, CoordinatorID: in.CoordinatorID, OrderID: in.OfferID,
		FiatAmount: fiat, FiatCurrency: in.FiatCurrency, PaymentMethod: in.PaymentMethod,
		MaxBondSat: in.MaxBondSat, MaxEscrowSat: in.MaxPaymentSat, RoutingFeeSat: in.RoutingFeeSat,
		CredentialID: in.CredentialID, QuoteID: in.QuoteID,
		Terms: in.NativeTerms, BondFeeSat: in.BondFeeSat, EscrowFeeSat: in.EscrowFeeSat,
	})
}

func (t *Taker) QuoteRoboSats(ctx context.Context, in robosats.QuoteInput) (*robosats.NativeTerms, error) {
	if t.robosatsExec == nil || !t.robosatsExec.Enabled {
		return nil, robosats.ErrDisabled()
	}
	_, token, err := t.latestRoboSatsCredential(ctx)
	if err != nil {
		return nil, fmt.Errorf("load RoboSats robot credential: %w", err)
	}
	if strings.TrimSpace(token) == "" {
		return nil, robosats.ErrNoRobot()
	}
	api, err := t.robosatsExec.Dial(in.CoordinatorID, token)
	if err != nil {
		return nil, robosats.ErrCoordinatorUnknown(in.CoordinatorID, err)
	}
	client, ok := api.(*robosats.Client)
	if !ok {
		return nil, fmt.Errorf("RoboSats quote client unavailable (dialer returned %T)", api)
	}
	return client.Quote(ctx, in)
}

func (t *Taker) PrepareRoboSats(ctx context.Context, in OfferInput) (*robosats.Session, error) {
	if err := t.CheckRoboSats(ctx, in); err != nil {
		return nil, err
	}
	id, _, err := t.latestRoboSatsCredential(ctx)
	if err != nil {
		return nil, err
	}
	s := &robosats.Session{Phase: robosats.PhaseCreated, CreatedAt: time.Now().UTC(), Payments: map[string]*robosats.Payment{}, Request: robosats.TakeRequest{
		RequestID: in.RequestID, CoordinatorID: in.CoordinatorID, OrderID: in.OfferID, FiatAmount: strconv.FormatFloat(in.FiatAmount, 'f', 2, 64), FiatCurrency: in.FiatCurrency, PaymentMethod: in.PaymentMethod, CredentialID: id, QuoteID: in.QuoteID, MaxBondSat: in.MaxBondSat, MaxEscrowSat: in.MaxPaymentSat, RoutingFeeSat: in.RoutingFeeSat, BondFeeSat: in.BondFeeSat, EscrowFeeSat: in.EscrowFeeSat, Terms: in.NativeTerms,
	}}
	if in.NativeTerms == nil {
		return nil, fmt.Errorf("RoboSats native quote terms missing")
	}
	s.Request.NodePubKey = in.NativeTerms.NodePubKey
	if err := t.robosatsExec.SnapshotIdentity(ctx, s); err != nil {
		return nil, err
	}
	return s, nil
}

func (t *Taker) RoboSatsLiquidityPrepared(ctx context.Context, id uint64, mark bool) (bool, error) {
	if t.robosatsExec == nil {
		return false, fmt.Errorf("RoboSats coordinator unavailable")
	}
	store := t.robosatsExec.Store
	unlock, err := store.LockRoboSats(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	s, err := store.LoadRoboSatsSession(ctx, id)
	if err != nil {
		return false, err
	}
	if s == nil {
		return false, fmt.Errorf("RoboSats admitted session missing")
	}
	if mark {
		s.PreparationComplete = true
		err = store.SaveRoboSatsSession(ctx, s)
	}
	return s.PreparationComplete, err
}

func (t *Taker) takeRoboSats(ctx context.Context, in OfferInput) (*TakeResult, error) {
	if t.robosatsExec != nil {
		if t.repo != nil {
			s, err := t.repo.LoadRoboSatsSession(ctx, in.RequestID)
			if err != nil {
				return nil, err
			}
			if s != nil {
				if s.Request.OrderID != in.OfferID || s.Request.CoordinatorID != in.CoordinatorID {
					return nil, fmt.Errorf("RoboSats bound offer mismatch")
				}
				result, err := t.robosatsExec.Take(ctx, s.Request)
				if err != nil {
					return nil, err
				}
				return roboTakeResult(result, in)
			}
		}
		if in.CredentialID == 0 {
			id, _, err := t.latestRoboSatsCredential(ctx)
			if err != nil {
				return nil, err
			}
			in.CredentialID = id
		}
		fiat := strconv.FormatFloat(in.FiatAmount, 'f', -1, 64)
		result, err := t.robosatsExec.Take(ctx, robosats.TakeRequest{
			RequestID: in.RequestID, CoordinatorID: in.CoordinatorID, OrderID: in.OfferID,
			FiatAmount: fiat, FiatCurrency: in.FiatCurrency, PaymentMethod: in.PaymentMethod,
			MaxBondSat: in.MaxBondSat, MaxEscrowSat: in.MaxPaymentSat, RoutingFeeSat: in.RoutingFeeSat,
			CredentialID: in.CredentialID, QuoteID: in.QuoteID,
		})
		if err != nil {
			return nil, err
		}
		return roboTakeResult(result, in)
	}
	if t.robosats == nil {
		return nil, fmt.Errorf("robosats client is not configured")
	}
	client := t.robosats
	if token, err := t.latestRoboSatsToken(ctx); err != nil {
		log.Printf("dexaccount: failed to refresh Robosats token from database; retaining current database-loaded client token: %v", err)
	} else if token != "" {
		client = t.robosats.WithAuthToken(token)
	}
	fiat := strconv.FormatFloat(in.FiatAmount, 'f', -1, 64)
	position, err := client.TakeOfferWithAmount(ctx, in.OfferID, fiat)
	if err != nil {
		return nil, err
	}
	exec := map[string]any{
		"exchange":    "robosats",
		"offer_id":    in.OfferID,
		"position_id": position.ID,
		"position":    position,
	}
	addr, inv := extractRoboSatsDeposit(position)
	return &TakeResult{
		Execution:      exec,
		DepositAddress: addr,
		LNInvoice:      inv,
	}, nil
}

func roboTakeResult(result *robosats.TakeResult, in OfferInput) (*TakeResult, error) {
	if result == nil || !result.Funded {
		return nil, fmt.Errorf("robosats: seller escrow has not been confirmed")
	}
	return &TakeResult{Execution: map[string]any{"exchange": "robosats", "offer_id": in.OfferID, "position_id": result.OrderID, "coordinator_id": in.CoordinatorID, "robosats_session_id": result.SessionID, "robosats_trade_ref": robosats.TradeRef(in.CoordinatorID, result.OrderID), "robosats_funded": true, "payment_hash": result.PaymentHash, "amount_sat": result.AmountSat, "phase": result.Phase}}, nil
}

func (t *Taker) pollRoboSatsDeposit(ctx context.Context, execution map[string]any) (string, string, error) {
	positionID := StringField(execution, "position_id")
	if positionID == "" {
		return "", "", fmt.Errorf("robosats: position_id missing from execution")
	}
	client := t.robosats
	if token, err := t.latestRoboSatsToken(ctx); err == nil && token != "" {
		client = t.robosats.WithAuthToken(token)
	}
	position, err := client.GetPosition(ctx, positionID)
	if err != nil {
		return "", "", err
	}
	addr, inv := extractRoboSatsDeposit(position)
	return addr, inv, nil
}

func (t *Taker) latestRoboSatsCredential(ctx context.Context) (int64, string, error) {
	if t.repo == nil {
		return 0, "", nil
	}
	keys, err := t.repo.GetActiveAPIKeysForProvider(ctx, "Robosats")
	if err != nil {
		return 0, "", err
	}
	for _, key := range keys {
		if token := strings.TrimSpace(key.APIKey); token != "" {
			return int64(key.ID), token, nil
		}
	}
	return 0, "", nil
}

func (t *Taker) latestRoboSatsToken(ctx context.Context) (string, error) {
	_, token, err := t.latestRoboSatsCredential(ctx)
	return token, err
}

func extractRoboSatsDeposit(position *robosats.Position) (address, invoice string) {
	if position == nil {
		return "", ""
	}
	for _, inv := range []string{position.EscrowInvoice, position.BondInvoice} {
		if looksLikeBolt11(inv) {
			return "", inv
		}
	}
	if len(position.Raw) > 0 {
		var raw map[string]any
		if err := json.Unmarshal(position.Raw, &raw); err == nil {
			for _, key := range []string{"escrow_invoice", "bond_invoice", "invoice", "bolt11", "ln_invoice", "payout_invoice"} {
				if inv := StringField(raw, key); looksLikeBolt11(inv) {
					return "", inv
				}
			}
			for _, key := range []string{"escrow_address", "deposit_address", "address", "bond_address"} {
				if addr := StringField(raw, key); LooksLikeOnChainAddress(addr) {
					return addr, ""
				}
			}
		}
	}
	return "", ""
}

func looksLikeBolt11(inv string) bool {
	lower := strings.ToLower(strings.TrimSpace(inv))
	return strings.HasPrefix(lower, "lnbc") || strings.HasPrefix(lower, "lntb") || strings.HasPrefix(lower, "lnbcrt")
}

// DefaultSatPerVbyte is the conservative on-chain fee rate used for LND→DEX relay.
func DefaultSatPerVbyte() int64 {
	return defaultSatPerVbyte
}

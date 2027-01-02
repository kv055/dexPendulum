package dexaccount

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"commons/peach"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/bisq2"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl/escrow"
	"dexTakerController/internal/exchangeconnectors/dex/mostro"
	"dexTakerController/internal/exchangeconnectors/dex/robosats"
	"dexTakerController/internal/releaseerr"

	"github.com/btcsuite/btcd/btcec/v2"
)

// HodlHodlEscrowConfig holds the secrets needed to sign a HodlHodl release locally: the
// account-level encrypted seed and the payment password that decrypts it. Both ship via
// dotenvx .env.enc; neither is logged.
type HodlHodlEscrowConfig struct {
	EncryptedSeed   string
	PaymentPassword string
}

// contractKey derives our private key for the escrow with the given index.
func (c HodlHodlEscrowConfig) contractKey(index uint32) (*btcec.PrivateKey, error) {
	if strings.TrimSpace(c.EncryptedSeed) == "" || strings.TrimSpace(c.PaymentPassword) == "" {
		return nil, fmt.Errorf("hodlhodl escrow seed/payment password not configured")
	}
	seed, err := escrow.DecryptSeed(c.EncryptedSeed, c.PaymentPassword)
	if err != nil {
		return nil, err
	}
	return escrow.DeriveKey(seed, index)
}

var ErrRoboSatsAwaitingBuyerFiatSent = robosats.ErrAwaitingBuyerFiatSent

// ErrBisqAwaitingBuyerPaymentStarted is returned before ConfirmPaymentReceived
// is called when Bisq explicitly reports the trade is still in an earlier phase
// (before the buyer marked fiat sent), so the worker can retry safely without
// parking the trade as an uncertain release.
var ErrBisqAwaitingBuyerPaymentStarted = errors.New("bisq: buyer has not marked payment started yet")

// ErrHodlHodlAwaitingBuyerPaid is returned before signing a HodlHodl release
// when fiat arrived in the bank before the buyer clicked "I've paid" on
// HodlHodl, so the release worker retries safely instead of parking on tick 1.
var ErrHodlHodlAwaitingBuyerPaid = errors.New("hodlhodl: buyer has not marked contract paid yet")

const (
	// Bisq's GrpcWalletsService rate-limits GetTransactions to 1 req/s.
	defaultBisqDepositPollInterval = 1200 * time.Millisecond
	bisqDepositPollAttempts        = 5
)

// Releaser performs the Stage-6 BTC release on a DEX, dispatching per venue. It mirrors
// Taker: HodlHodl signs a multisig release locally, while Bisq and RoboSats issue a single
// confirm call (their daemon/coordinator holds the keys and settles).
type Releaser struct {
	repo             *db.TransactionRepository
	bisq             *bisq.Client
	bisq2            *bisq2.Client
	hodlhodl         *hodlhodl.Client
	robosats         *robosats.Coordinator
	mostro           *mostro.Manager
	peach            *peach.Client
	peachFactory     PeachFactory
	rawTxFetcher     PeachRawTxFetcher
	hhEscrow         HodlHodlEscrowConfig
	bisqPollInterval time.Duration
}

// NewReleaser creates a Releaser backed by the configured DEX clients and HodlHodl escrow
// secrets.
func NewReleaser(
	repo *db.TransactionRepository,
	bisqClient *bisq.Client,
	hodlhodlClient *hodlhodl.Client,
	robosatsCoordinator *robosats.Coordinator,
	hhEscrow HodlHodlEscrowConfig,
) *Releaser {
	return &Releaser{
		repo:     repo,
		bisq:     bisqClient,
		hodlhodl: hodlhodlClient,
		robosats: robosatsCoordinator,
		hhEscrow: hhEscrow,
	}
}

func (r *Releaser) WithMostro(m *mostro.Manager) *Releaser { r.mostro = m; return r }

func (r *Releaser) WithBisq2(c *bisq2.Client) *Releaser { r.bisq2 = c; return r }

func (r *Releaser) WithPeach(c *peach.Client) *Releaser { r.peach = c; return r }

func (r *Releaser) WithPeachFactory(f PeachFactory) *Releaser { r.peachFactory = f; return r }

func (r *Releaser) WithRawTxFetcher(f PeachRawTxFetcher) *Releaser { r.rawTxFetcher = f; return r }

// ReleaseInput identifies the trade to release.
type ReleaseInput struct {
	RequestID uint64
	// Exchange is the DEX venue slug (e.g. "hodlhodl", "bisq", "robosats").
	Exchange string
	// ContractID is the venue-native contract/trade/order id taken from execution.
	ContractID string
	// Execution is our stored record of the trade from when it was taken and
	// funded. HodlHodl and Peach releases are checked against it before signing.
	Execution map[string]any
}

// ReleaseResult is the outcome of a release.
type ReleaseResult struct {
	// ReleaseTxID is the on-chain release/payout transaction id when the venue exposes one.
	ReleaseTxID string
	// Verified reports that read-only venue reconciliation confirmed the release
	// even when the venue settles over Lightning without an on-chain txid.
	Verified bool
	// Raw carries any extra venue-specific detail worth persisting.
	Raw map[string]any
}

// HasVerifiedPayout reports whether the result carries verified release proof
// (either an on-chain payout txid or a read-only Lightning release confirmation).
func (r *ReleaseResult) HasVerifiedPayout() bool {
	return r != nil && (strings.TrimSpace(r.ReleaseTxID) != "" || r.Verified)
}

// SecurityDepositReturnInput identifies the post-release collateral return for
// a hedgeless bid. A memo allows lookup, but cannot enforce idempotency.
type SecurityDepositReturnInput struct {
	LookupOnly  bool
	RequestID   uint64
	Exchange    string
	ContractID  string
	PoolAddress string
	Memo        string
}

// SecurityDepositReturnResult records how a venue returned the collateral.
// RoboSats unlocks it in-place, while Bisq exposes a separate on-chain tx.
type SecurityDepositReturnResult struct {
	Method string
	TxID   string
}

// ReconcileRelease is strictly read-only. Only a payout for this exact
// contract is sufficient evidence to resume downstream settlement.
func (r *Releaser) ReconcileRelease(ctx context.Context, in ReleaseInput) (*ReleaseResult, error) {
	switch db.DexPlatformFromSlug(in.Exchange) {
	case db.DexHodlHodl:
		if r.hodlhodl != nil {
			contract, err := r.hodlhodl.GetContract(ctx, in.ContractID)
			if err != nil {
				return nil, err
			}
			if payout := hodlPayout(contract); payout != nil && contract.ID == in.ContractID {
				return payout, nil
			}
		}
	case db.DexBisq:
		if r.bisq != nil {
			trade, err := r.bisq.GetPosition(ctx, in.ContractID)
			if err != nil {
				return nil, err
			}
			if trade != nil && trade.TradeID == in.ContractID && trade.PayoutPublished() &&
				!trade.HasFailed && trade.ErrorMessage == "" && !trade.InDispute() && strings.TrimSpace(trade.PayoutTxID) != "" {
				return &ReleaseResult{ReleaseTxID: trade.PayoutTxID}, nil
			}
		}
	case db.DexRoboSats:
		if r.robosats != nil {
			pos, released, err := r.robosats.CheckBoundRelease(ctx, in.RequestID, in.ContractID)
			if err != nil {
				return nil, err
			}
			if released && pos != nil {
				return &ReleaseResult{
					Verified: true,
					Raw: map[string]any{
						"exchange":           "robosats",
						"order_id":           pos.ID,
						"robosats_trade_ref": in.ContractID,
						"status":             pos.Status,
					},
				}, nil
			}
		}
	case db.DexMostro:
		if r.mostro != nil {
			complete, err := r.mostro.Reconcile(ctx, in.RequestID, in.ContractID)
			if err != nil {
				return nil, err
			}
			if complete {
				return &ReleaseResult{
					Verified: true,
					Raw: map[string]any{
						"exchange": "mostro",
						"order_id": in.ContractID,
						"state":    "released",
					},
				}, nil
			}
		}
	case db.DexPeachBitcoin:
		return r.reconcilePeachRelease(ctx, in.ContractID)
	}
	return nil, fmt.Errorf("no verified payout for %s contract %s", in.Exchange, in.ContractID)
}

// Release releases the escrowed BTC to the buyer on the given DEX. Errors from
// before the venue's release call carry releaseerr.NotSent; any other error
// means the BTC may already have been released.
func (r *Releaser) Release(ctx context.Context, in ReleaseInput) (*ReleaseResult, error) {
	contractID := strings.TrimSpace(in.ContractID)
	if contractID == "" {
		return nil, releaseerr.MarkNotSent(fmt.Errorf("dexaccount: contract_id is required to release"))
	}

	switch db.DexPlatformFromSlug(in.Exchange) {
	case db.DexMostro:
		if r.mostro == nil {
			return nil, releaseerr.MarkNotSent(fmt.Errorf("mostro client is not configured"))
		}
		if err := r.mostro.Release(ctx, in.RequestID, contractID); err != nil {
			return nil, err
		}
		return &ReleaseResult{Verified: true, Raw: map[string]any{"exchange": "mostro", "order_id": contractID, "state": "released"}}, nil
	case db.DexHodlHodl:
		return r.releaseHodlHodl(ctx, contractID, in.Execution)
	case db.DexBisq:
		return r.releaseBisq(ctx, contractID)
	case db.DexBisq2:
		return r.releaseBisq2(ctx, contractID)
	case db.DexRoboSats:
		return r.releaseRoboSats(ctx, in.RequestID, contractID)
	case db.DexPeachBitcoin:
		return r.releasePeach(ctx, contractID, in.Execution)
	default:
		return nil, releaseerr.MarkNotSent(fmt.Errorf("dexaccount: release not supported for exchange %q", in.Exchange))
	}
}

// ReturnSecurityDeposit moves or unlocks hedgeless collateral after the DEX
// release. HodlHodl currently has no security deposit and is therefore a no-op.
func (r *Releaser) ReturnSecurityDeposit(ctx context.Context, in SecurityDepositReturnInput) (*SecurityDepositReturnResult, error) {
	contractID := strings.TrimSpace(in.ContractID)
	if contractID == "" {
		return nil, fmt.Errorf("dexaccount: contract_id is required to return security deposit")
	}
	switch db.DexPlatformFromSlug(in.Exchange) {
	case db.DexBisq:
		if r.bisq == nil {
			return nil, fmt.Errorf("bisq client is not configured")
		}
		address, memo := strings.TrimSpace(in.PoolAddress), strings.TrimSpace(in.Memo)
		if address == "" || memo == "" {
			return nil, fmt.Errorf("bisq pool address and stable memo are required")
		}
		if existing, err := r.bisq.TransactionByMemo(ctx, memo); err != nil {
			return nil, fmt.Errorf("find prior Bisq deposit return: %w", err)
		} else if existing != nil {
			return &SecurityDepositReturnResult{Method: "bisq_withdraw_funds", TxID: existing.TxID}, nil
		}
		if in.LookupOnly {
			return nil, fmt.Errorf("previous Bisq withdrawal with memo %q is not visible yet; refusing to resubmit", memo)
		}
		pollInterval := r.bisqPollInterval
		if pollInterval <= 0 {
			pollInterval = defaultBisqDepositPollInterval
		}
		if err := r.bisq.WithdrawFunds(ctx, contractID, address, memo); err != nil {
			// A lost RPC response is ambiguous. Wait past Bisq's 1 req/s
			// GetTransactions limiter before re-reading wallet history so the
			// lookup does not immediately fail with ResourceExhausted.
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("withdraw Bisq trade funds: %w", err)
			case <-time.After(pollInterval):
			}
			if existing, lookupErr := r.bisq.TransactionByMemo(ctx, memo); lookupErr == nil && existing != nil {
				return &SecurityDepositReturnResult{Method: "bisq_withdraw_funds", TxID: existing.TxID}, nil
			}
			return nil, fmt.Errorf("withdraw Bisq trade funds: %w", err)
		}
		for attempt := 0; attempt < bisqDepositPollAttempts; attempt++ {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(pollInterval):
			}
			existing, err := r.bisq.TransactionByMemo(ctx, memo)
			if err == nil && existing != nil {
				return &SecurityDepositReturnResult{Method: "bisq_withdraw_funds", TxID: existing.TxID}, nil
			}
		}
		return nil, fmt.Errorf("bisq deposit-return transaction was not observable by memo %q", memo)
	case db.DexMostro:
		if r.mostro == nil {
			return nil, fmt.Errorf("mostro client is not configured")
		}
		if err := r.mostro.Release(ctx, in.RequestID, contractID); err != nil {
			return nil, err
		}
		return &SecurityDepositReturnResult{Method: "mostro_bond_cancellation_verified"}, nil
	case db.DexRoboSats:
		return &SecurityDepositReturnResult{Method: "robosats_automatic_bond_unlock"}, nil
	case db.DexHodlHodl:
		return &SecurityDepositReturnResult{Method: "not_required"}, nil
	case db.DexBisq2:
		return &SecurityDepositReturnResult{Method: "not_required"}, nil
	case db.DexPeachBitcoin:
		return &SecurityDepositReturnResult{Method: "not_required"}, nil
	default:
		return nil, fmt.Errorf("dexaccount: security-deposit return not supported for exchange %q", in.Exchange)
	}
}

// releaseHodlHodl signs the multisig release locally and submits it.
func (r *Releaser) releaseHodlHodl(ctx context.Context, contractID string, execution map[string]any) (*ReleaseResult, error) {
	signedHex, released, err := r.signHodlHodlRelease(ctx, contractID, execution)
	if err != nil {
		return nil, releaseerr.MarkNotSent(err)
	}
	if released != nil {
		return released, nil
	}
	updated, err := r.hodlhodl.SubmitReleaseTransaction(ctx, contractID, signedHex)
	if err != nil {
		return nil, fmt.Errorf("submit release transaction: %w", err)
	}
	if updated == nil || updated.ID != contractID {
		return nil, fmt.Errorf("hodlhodl: missing payout receipt for contract %s", contractID)
	}
	if payout := hodlPayout(updated); payout != nil {
		return payout, nil
	}
	if strings.TrimSpace(updated.Escrow.ReleaseTransactionID) == "" {
		return nil, fmt.Errorf("hodlhodl: missing payout receipt for contract %s", contractID)
	}
	return &ReleaseResult{
		ReleaseTxID: updated.Escrow.ReleaseTransactionID,
		Raw: map[string]any{
			"exchange":    "hodlhodl",
			"contract_id": contractID,
			"status":      string(updated.Status),
		},
	}, nil
}

// hodlPayout returns the payout of a completed contract, or nil without proof of
// one. HodlHodl completes a contract and reports the released amount before it
// knows the transaction id. "Completed" alone proves nothing: a dispute settled
// between the parties ends there too, also when the BTC came back to us.
func hodlPayout(c *hodlhodl.Contract) *ReleaseResult {
	if c == nil || c.Status != hodlhodl.ContractCompleted {
		return nil
	}
	txID := strings.TrimSpace(c.Escrow.ReleaseTransactionID)
	released, err := strconv.ParseFloat(strings.TrimSpace(c.Escrow.AmountReleased), 64)
	if txID == "" && (err != nil || !(released > 0)) {
		return nil
	}
	return &ReleaseResult{ReleaseTxID: txID, Verified: true, Raw: map[string]any{
		"exchange": "hodlhodl", "contract_id": c.ID, "status": string(c.Status),
	}}
}

// signHodlHodlRelease fetches the contract (for the escrow index + witness script) and
// the unsigned release transaction, checks that it spends the escrow this trade funded,
// decrypts and derives the per-contract key and signs locally. It submits nothing. An
// already completed contract returns its payout instead.
func (r *Releaser) signHodlHodlRelease(ctx context.Context, contractID string, execution map[string]any) (string, *ReleaseResult, error) {
	if r.hodlhodl == nil {
		return "", nil, fmt.Errorf("hodlhodl client is not configured")
	}
	if strings.TrimSpace(r.hhEscrow.EncryptedSeed) == "" || strings.TrimSpace(r.hhEscrow.PaymentPassword) == "" {
		return "", nil, fmt.Errorf("hodlhodl escrow seed/payment password not configured")
	}

	contract, err := r.hodlhodl.GetContract(ctx, contractID)
	if err != nil {
		return "", nil, fmt.Errorf("get contract: %w", err)
	}
	if contract == nil || contract.ID != contractID || !strings.EqualFold(contract.YourRole, "seller") {
		return "", nil, releaseerr.Refusef("hodlhodl: release contract identity mismatch")
	}
	if payout := hodlPayout(contract); payout != nil {
		return "", payout, nil
	}
	if contract.Status == hodlhodl.ContractPending || contract.Status == hodlhodl.ContractDepositing || contract.Status == hodlhodl.ContractInProgress {
		return "", nil, fmt.Errorf("%w (contract %s status=%s)", ErrHodlHodlAwaitingBuyerPaid, contractID, contract.Status)
	}
	if contract.Status != hodlhodl.ContractPaid {
		return "", nil, releaseerr.Refusef("hodlhodl: contract %s is not awaiting release (status=%s)", contractID, contract.Status)
	}
	witnessScript, err := hex.DecodeString(strings.TrimSpace(contract.Escrow.WitnessScript))
	if err != nil {
		return "", nil, releaseerr.Refusef("decode escrow witness script: %w", err)
	}

	rt, err := r.hodlhodl.GetReleaseTransaction(ctx, contractID)
	if err != nil {
		return "", nil, fmt.Errorf("get release transaction: %w", err)
	}
	if rt == nil {
		return "", nil, fmt.Errorf("hodlhodl: empty release transaction for contract %s", contractID)
	}
	goesToBuyer, err := strconv.ParseFloat(strings.TrimSpace(rt.GoesToBuyer), 64)
	if err != nil {
		return "", nil, releaseerr.Refusef("hodlhodl: release for contract %s has unreadable buyer payout %q", contractID, rt.GoesToBuyer)
	}
	fundingTxs, err := r.releaseFundingTxs(ctx, rt.Hex)
	if err != nil {
		return "", nil, err
	}
	if err := escrow.VerifyRelease(rt.Hex, witnessScript, escrow.ReleaseTerms{
		EscrowAddress: StringField(execution, "escrow_address"),
		InAmounts:     rt.InAmounts,
		GoesToBuyer:   BTCToSats(goesToBuyer),
	}, fundingTxs); err != nil {
		return "", nil, releaseerr.Refusef("hodlhodl: release for contract %s does not match the funded trade: %w", contractID, err)
	}

	key, err := r.hhEscrow.contractKey(contract.Escrow.Index)
	if err != nil {
		return "", nil, err
	}
	signedHex, err := escrow.SignRelease(rt.Hex, rt.InAmounts, witnessScript, key)
	if err != nil {
		return "", nil, releaseerr.Refusef("%w", err)
	}
	return signedHex, nil, nil
}

// releaseFundingTxs loads the transactions a release spends from our own Bitcoin
// source. A failed lookup is not a refusal: the worker tries again.
func (r *Releaser) releaseFundingTxs(ctx context.Context, unsignedHex string) (map[string]string, error) {
	ids, err := escrow.InputTxIDs(unsignedHex)
	if err != nil {
		return nil, releaseerr.Refusef("hodlhodl: %w", err)
	}
	if r.rawTxFetcher == nil {
		return nil, fmt.Errorf("hodlhodl: no Bitcoin transaction source is configured to verify the escrow")
	}
	txs := make(map[string]string, len(ids))
	for _, id := range ids {
		if txs[id], err = r.rawTxFetcher.FetchTransactionHex(ctx, id); err != nil {
			return nil, fmt.Errorf("hodlhodl: fetch escrow funding transaction %s: %w", id, err)
		}
	}
	return txs, nil
}

// releaseBisq tells the bisq daemon the fiat arrived; it signs+broadcasts the payout
// internally.
func (r *Releaser) releaseBisq(ctx context.Context, tradeID string) (*ReleaseResult, error) {
	released, err := r.checkBisqRelease(ctx, tradeID)
	if err != nil {
		return nil, releaseerr.MarkNotSent(err)
	}
	if released != nil {
		return released, nil
	}
	if err := r.bisq.ConfirmPaymentReceived(ctx, tradeID); err != nil {
		return nil, fmt.Errorf("confirm payment received: %w", err)
	}
	result := &ReleaseResult{Raw: map[string]any{"exchange": "bisq", "trade_id": tradeID}}
	if trade, err := r.bisq.GetPosition(ctx, tradeID); err == nil && trade != nil && trade.TradeID == tradeID {
		result.ReleaseTxID = trade.PayoutTxID
		result.Raw["state"] = trade.State
		result.Raw["phase"] = trade.Phase
	}
	return result, nil
}

// checkBisqRelease reads the live trade and refuses a release once it has entered a
// dispute or failed. It confirms nothing. An already published payout is returned.
func (r *Releaser) checkBisqRelease(ctx context.Context, tradeID string) (*ReleaseResult, error) {
	if r.bisq == nil {
		return nil, fmt.Errorf("bisq client is not configured")
	}
	existing, err := r.bisq.GetPosition(ctx, tradeID)
	if err != nil {
		return nil, fmt.Errorf("check bisq trade before release: %w", err)
	}
	if existing == nil {
		return nil, fmt.Errorf("bisq: trade %s not found", tradeID)
	}
	if existing.TradeID != tradeID {
		return nil, releaseerr.Refusef("bisq: trade identity mismatch before release")
	}
	if existing.InDispute() {
		return nil, releaseerr.Refusef("bisq: refusing release for trade %s in dispute (%s)", tradeID, existing.DisputeState)
	}
	if existing.HasFailed || strings.TrimSpace(existing.ErrorMessage) != "" {
		return nil, releaseerr.Refusef("bisq: refusing release for failed trade %s (%s)", tradeID, strings.TrimSpace(existing.ErrorMessage))
	}
	if existing.PayoutPublished() && strings.TrimSpace(existing.PayoutTxID) != "" {
		return &ReleaseResult{
			ReleaseTxID: existing.PayoutTxID,
			Raw: map[string]any{
				"exchange": "bisq",
				"trade_id": tradeID,
				"state":    existing.State,
				"phase":    existing.Phase,
			},
		}, nil
	}
	if !existing.FiatSent() {
		return nil, fmt.Errorf("%w (trade %s phase=%s)", ErrBisqAwaitingBuyerPaymentStarted, tradeID, existing.Phase)
	}
	return nil, nil
}

func (r *Releaser) releaseBisq2(ctx context.Context, tradeID string) (*ReleaseResult, error) {
	if r.bisq2 == nil {
		return nil, releaseerr.MarkNotSent(fmt.Errorf("bisq2 client is not configured"))
	}
	if err := r.bisq2.ConfirmFiatReceipt(ctx, tradeID); err != nil {
		err = fmt.Errorf("bisq2: confirm fiat receipt: %w", err)
		// Without a connection to the daemon no request left this process.
		var conn *net.OpError
		if errors.As(err, &conn) && conn.Op == "dial" {
			err = releaseerr.MarkNotSent(err)
		}
		return nil, err
	}
	return &ReleaseResult{Raw: map[string]any{"exchange": "bisq2", "trade_id": tradeID, "event": "SELLER_CONFIRM_FIAT_RECEIPT"}}, nil
}

// Release with the same robot and coordinator that funded this transaction.
func (r *Releaser) releaseRoboSats(ctx context.Context, requestID uint64, ref string) (*ReleaseResult, error) {
	if r.robosats == nil {
		return nil, releaseerr.MarkNotSent(fmt.Errorf("robosats coordinator is not configured"))
	}
	pos, err := r.robosats.ConfirmBoundFiat(ctx, requestID, ref)
	if err != nil {
		return nil, fmt.Errorf("confirm fiat received: %w", err)
	}
	return &ReleaseResult{Raw: map[string]any{"exchange": "robosats", "order_id": pos.ID, "robosats_trade_ref": ref, "status": pos.Status}}, nil
}

// robosatsTokenForRepo returns the first active stored Robosats robot token, or "" if none
// (best-effort; errors are logged and treated as no token).
func robosatsTokenForRepo(ctx context.Context, repo *db.TransactionRepository) string {
	if repo == nil {
		return ""
	}
	keys, err := repo.GetActiveAPIKeysForProvider(ctx, "Robosats")
	if err != nil {
		log.Printf("dexaccount: load Robosats token: %v", err)
		return ""
	}
	for _, key := range keys {
		if token := strings.TrimSpace(key.APIKey); token != "" {
			return token
		}
	}
	return ""
}

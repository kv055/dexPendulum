//go:build tradesim

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"commons/tradesim"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	"dexTakerController/internal/pretrade"
	"gorm.io/gorm"
)

var failures = []string{
	"crash-after-fill", "spot-timeout", "partial-fill", "hedge-failed", "hedge-timeout",
	"withdraw-timeout", "withdraw-unknown", "withdraw-stuck", "offer-gone", "fiat-missing",
	"release-timeout", "release-unknown", "close-failed", "close-timeout", "deposit-missing",
	"database-offline", "restart-before-release", "spot-no-fill", "refill-no-fill", "dex-cancelled",
}

// Only the external account snapshot crosses the crash boundary. The fresh
// controller must discover the trade and its progress from PostgreSQL.
func (v *venue) crash() {
	if err := json.NewEncoder(os.Stdout).Encode(v); err != nil {
		log.Fatal(err)
	}
	os.Exit(77)
}

func crashChild(repo *db.TransactionRepository) {
	s := &simulation{Scenario: scenarios[0]}
	if err := json.NewDecoder(os.Stdin).Decode(&s.Quote); err != nil {
		log.Fatal(err)
	}
	s.Venue = newVenue(s.Scenario, s.Quote.Offer)
	s.Venue.fault = "crash-after-fill"
	s.wire(repo)
	log.Fatal("did not terminate at fill: ", s.start(context.Background()))
}

func (s *simulation) crashAtFill(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(s.Quote)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, exe, "--crash-after-fill")
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 77 {
		return fmt.Errorf("unexpected crash result: %v", err)
	}
	return json.Unmarshal(out, s.Venue)
}

func (v *venue) ReconcileRelease(_ context.Context, in dexaccount.ReleaseInput) (*dexaccount.ReleaseResult, error) {
	v.Calls.Lookup++
	if v.fault == "release-unknown" || !v.released || in.ContractID != v.contract || in.RequestID != v.requestID || in.Exchange != "hodlhodl" {
		return nil, errors.New("no verifiable payout")
	}
	return &dexaccount.ReleaseResult{ReleaseTxID: v.txid(3)}, nil
}

func (s *simulation) until(ctx context.Context, target string) error {
	for i := 0; i < 14; i++ {
		if s.Next == target {
			return nil
		}
		if err := s.advance(ctx); err != nil {
			return fmt.Errorf("advancing to %s: %w", target, err)
		}
	}
	return fmt.Errorf("did not reach %s", target)
}

func (s *simulation) tick(ctx context.Context) error {
	s.relay.SimulationTick(ctx)
	s.flow.SimulationRefillTick(ctx)
	s.release.SimulationSweep(ctx)
	s.release.SimulationTick(ctx)
	return s.health.Run(ctx)
}

// Check intermediate balances as well as closed trades. A stopped trade may
// still own BTC at the venue, in flight, in escrow or as a returning bond.
func (v *venue) accounted() error {
	b, r, c := v.Balances, v.Receipts, v.Calls
	buys := 1
	if v.fault == "refill-no-fill" {
		buys = 2 // The first order closed empty.
	}
	opens := 1
	if v.fault == "hedge-failed" {
		opens = 3 // Every order was refused.
	}
	if v.refunded {
		opens = 2 // The BTC came back after its hedge was closed.
	}
	if c.Buy != buys || c.Open > opens || c.Withdraw > 1 || c.Take > 1 || c.Fund > 1 || c.Release > 1 || c.Close > 1 || c.Refund > 1 {
		return fmt.Errorf("unexpected financial calls %+v", c)
	}
	owned := b.SpotSat + b.PendingSat + b.PoolSat + b.ReserveSat + b.EscrowSat + b.DepositSat + b.ReturningSat
	spent := r.WithdrawalSat + r.MinerSat + r.DexSat + r.BuyerSat
	if owned+spent != initialPool+initialReserve+r.PurchasedSat ||
		b.CashCents+r.FilledCents+r.SpotFeeCents != initialCash || r.FilledCents != valueCents(r.PurchasedSat) ||
		b.MarginCents+b.LockedCents+r.OpenFeeCents+r.CloseFeeCents+r.FundingCents-r.HedgePnLCents != initialMargin ||
		b.DepositSat+b.ReturningSat+r.RefundedSat != r.PostedSat ||
		(c.Release != 0 && b.BankCents != paymentCents) || v.released != (r.BuyerSat == tradesim.PrincipalSat) {
		return fmt.Errorf("unreconciled balances %+v receipts %+v", b, r)
	}
	return nil
}

func (s *simulation) blocked(ctx context.Context, status db.TransactionStatus, refill string, review bool) error {
	for range 2 {
		if err := s.tick(ctx); err != nil {
			return err
		}
		if err := s.read(status, refill); err != nil {
			return err
		}
	}
	tx, err := s.repo.GetTransaction(s.ID)
	if err != nil {
		return err
	}
	if review && (tx.StatusReason == nil || strings.TrimSpace(*tx.StatusReason) == "") {
		return errors.New("missing operator review reason")
	}
	unlock, err := s.repo.BeginTrade(ctx, .01)
	if err == nil {
		unlock()
		return errors.New("admission allowed another trade while unresolved")
	}
	if !strings.Contains(err.Error(), "unresolved") {
		return err
	}
	return s.Venue.accounted()
}

func runFailure(conn *gorm.DB, repo *db.TransactionRepository, fault string) error {
	if !slices.Contains(failures, fault) || os.Getenv("SIM_CASE") == "" {
		return errors.New("invalid or unisolated fault")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	mode := pretrade.TradeModeHedgefullSingleCollateral
	if fault == "deposit-missing" {
		mode = tradesim.DepositScenario
	}
	if fault == "fiat-missing" || fault == "refill-no-fill" {
		mode = pretrade.TradeModeHedgelessDoubleCollateral
	}
	s, err := prepare(ctx, repo, mode)
	if err != nil {
		return err
	}
	v := s.Venue
	v.fault = fault
	if err := s.exercise(ctx, conn, fault); err != nil {
		return err
	}
	if err := v.accounted(); err != nil {
		return err
	}
	fmt.Printf("PASS %s · %s · complete=%t · refill=%q · short=%d sat\n", fault, s.Status, s.Complete, s.Refill, v.Balances.ShortSat)
	return nil
}

func (s *simulation) exercise(ctx context.Context, conn *gorm.DB, fault string) error {
	v := s.Venue
	switch fault {
	case "crash-after-fill", "spot-timeout", "partial-fill", "hedge-failed", "withdraw-unknown":
		if fault == "crash-after-fill" {
			if err := s.crashAtFill(ctx); err != nil {
				return err
			}
		} else {
			want := "returned 502:"
			if fault == "spot-timeout" {
				want = "returned 504:"
			}
			if err := s.start(ctx); err == nil || !strings.Contains(err.Error(), want) {
				return fmt.Errorf("expected controlled exchange failure (%s), got %v", want, err)
			}
		}
		q, err := s.repo.LoadExecutionQuote(ctx, s.Quote.ID)
		if err != nil {
			return err
		}
		if q.TransactionID == 0 {
			return errors.New("failed trade lost its quote binding")
		}
		s.ID = q.TransactionID
		_, fresh := connect()
		s.wire(fresh)
		if err := s.health.Run(ctx); err != nil {
			return err
		}
		switch fault {
		case "withdraw-unknown":
			if v.Balances.PendingSat != tradesim.PrincipalSat || v.Balances.ShortSat != tradesim.PrincipalSat || v.Calls.Take != 0 {
				return errors.New("incorrect pending withdrawal exposure")
			}
			// Never sent again; the program keeps looking the transfer up.
			return s.blocked(ctx, db.StatusCexTradeSuccessful, "", true)
		case "hedge-failed":
			if v.Calls.Open != 3 || v.Balances.SpotSat != grossSat || v.Balances.ShortSat != 0 || v.Calls.Withdraw != 0 {
				return errors.New("unexpected exposure after hedge failure")
			}
			return s.blocked(ctx, db.StatusHedgeFailedNeedsReview, "", true)
		case "partial-fill":
			if v.Calls.Open != 1 || v.Balances.SpotSat != partialSat || v.Balances.ShortSat != partialSat || v.Calls.Withdraw != 0 {
				return errors.New("a partial purchase was not hedged and kept")
			}
			return s.blocked(ctx, db.StatusCexTradeflowNeedsReview, "", true)
		default:
			if v.Balances.SpotSat != grossSat || v.Calls.Open != 0 || v.Calls.Withdraw != 0 {
				return errors.New("unverified spot fill advanced")
			}
			// Never bought again; the program keeps looking the purchase up.
			return s.blocked(ctx, db.StatusCexTradeflowStarted, "", true)
		}
	case "spot-no-fill":
		if err := s.start(ctx); err == nil || !strings.Contains(err.Error(), "returned 409:") {
			return fmt.Errorf("expected an empty order, got %v", err)
		}
		q, err := s.repo.LoadExecutionQuote(ctx, s.Quote.ID)
		if err != nil {
			return err
		}
		s.ID = q.TransactionID
		if err := s.tick(ctx); err != nil {
			return err
		}
		tx, err := s.repo.GetTransaction(s.ID)
		if err != nil {
			return err
		}
		s.Status, s.Complete = tx.Status, tx.TransactionComplete
		if !s.Complete || v.Calls.Open != 0 || v.Calls.Withdraw != 0 || v.Receipts.PurchasedSat != 0 {
			return errors.New("an empty order did not end the trade")
		}
		unlock, err := s.repo.BeginTrade(ctx, .01)
		if err != nil {
			return fmt.Errorf("an empty order still blocks new trades: %w", err)
		}
		unlock()
		return nil
	case "refill-no-fill":
		if err := s.start(ctx); err == nil || s.ID == 0 {
			return fmt.Errorf("expected a trade without a replacement purchase, got %v", err)
		}
		if err := s.read(db.StatusDexPositionTaken, "pending"); err != nil {
			return err
		}
		// A restarted worker repeats the purchase that provably bought nothing.
		_, fresh := connect()
		s.wire(fresh)
		s.flow.SimulationRefillTick(ctx)
		if err := s.read(db.StatusDexPositionTaken, "withdrawal_initiated"); err != nil {
			return err
		}
		s.Next = "confirm"
	case "withdraw-stuck":
		if err := s.until(ctx, "confirm"); err != nil {
			return err
		}
		if err := s.blocked(ctx, db.StatusCexCryptoWithdrawalInitiated, "", false); err != nil {
			return err
		}
		if v.Calls.Take != 0 || v.Balances.PendingSat != tradesim.PrincipalSat {
			return errors.New("unconfirmed funds spent")
		}
	case "offer-gone":
		if err := s.until(ctx, "relay"); err != nil {
			return err
		}
		s.relay.SimulationTick(ctx)
		if err := s.blocked(ctx, db.StatusDexTakenFundingNeedsReview, "", true); err != nil {
			return err
		}
		if v.Calls.Take != 1 || v.Calls.Fund != 0 || v.Balances.PoolSat != initialPool+tradesim.PrincipalSat || v.Balances.ShortSat != tradesim.PrincipalSat {
			return errors.New("lost track of funded wallet or short")
		}
		return nil
	case "fiat-missing":
		if err := s.until(ctx, "receive"); err != nil {
			return err
		}
		if err := s.blocked(ctx, db.StatusDexPositionTaken, "restored", false); err != nil {
			return err
		}
		if v.Calls.Release != 0 || v.Balances.BankCents != 0 || v.Balances.EscrowSat != tradesim.PrincipalSat {
			return errors.New("unpaid escrow released")
		}
		return nil
	case "dex-cancelled":
		if err := s.until(ctx, "receive"); err != nil {
			return err
		}
		v.cancelled = true
		if err := s.blocked(ctx, db.StatusDexPositionTaken, "", true); err != nil {
			return err
		}
		if v.Calls.Open != 1 || v.Calls.Close != 1 || v.Balances.ShortSat != 0 {
			return errors.New("a cancelled trade was hedged again before its BTC was back")
		}
		v.returnEscrow()
		_, fresh := connect()
		s.wire(fresh)
		if err := s.blocked(ctx, db.StatusTransactionNeedsReview, "", true); err != nil {
			return err
		}
		if v.Calls.Open != 2 || v.Calls.Close != 1 || v.Calls.Release != 0 || v.Balances.ShortSat != tradesim.PrincipalSat {
			return errors.New("returned BTC needs exactly one new hedge")
		}
		return nil
	case "release-unknown":
		if err := s.until(ctx, "release"); err != nil {
			return err
		}
		if !s.release.SimulationTick(ctx) || v.Calls.Lookup != 1 || !v.released {
			return errors.New("missing payout lookup")
		}
		if err := s.blocked(ctx, db.StatusTransactionNeedsReview, "", true); err != nil {
			return err
		}
		if v.Calls.Release != 1 || v.Calls.Close != 1 || v.Balances.ShortSat != 0 || v.Balances.LockedCents != 0 {
			return errors.New("unverified payout must stay under review with one release and a flat hedge")
		}
		return nil
	case "close-failed":
		if err := s.until(ctx, "settle"); err != nil {
			return err
		}
		if err := s.blocked(ctx, db.StatusDexPositionReleased, "", true); err != nil {
			return err
		}
		if v.Balances.ShortSat != tradesim.PrincipalSat || v.Calls.Close != 1 {
			return errors.New("untracked residual short")
		}
		return nil
	case "deposit-missing":
		if err := s.until(ctx, "refund"); err != nil {
			return err
		}
		if err := s.blocked(ctx, db.StatusDexPositionReleased, "awaiting_security_deposit", false); err != nil {
			return err
		}
		if v.Balances.ReturningSat != tradesim.DepositSat || v.Balances.PoolSat != initialPool-tradesim.DepositSat {
			return errors.New("missing collateral counted as available")
		}
	case "database-offline", "restart-before-release":
		if err := s.until(ctx, "release"); err != nil {
			return err
		}
		pool, err := conn.DB()
		if err != nil {
			return err
		}
		if err := pool.Close(); err != nil {
			return err
		}
		if fault == "database-offline" {
			if !s.release.SimulationTick(ctx) || v.Calls.Release != 0 {
				return errors.New("release attempted without database lock")
			}
		}
		_, fresh := connect()
		s.wire(fresh)
		if s.release.SimulationTick(ctx) {
			return errors.New("new queue unexpectedly populated")
		}
		s.release.SimulationSweep(ctx)
	case "hedge-timeout", "withdraw-timeout", "release-timeout", "close-timeout":
	default:
		return errors.New("unhandled failure")
	}
	if err := s.until(ctx, "done"); err != nil {
		return err
	}
	if fault == "release-timeout" && v.Calls.Lookup != 1 {
		return errors.New("payout not independently verified")
	}
	if !s.Complete || s.Audit == nil || !s.Audit.Passed {
		return errors.New("recovery failed reconciliation")
	}
	return nil
}

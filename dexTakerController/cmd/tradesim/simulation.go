//go:build tradesim

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"commons/tradesim"
	"dexTakerController/internal/api"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexrelay"
	"dexTakerController/internal/dexrelease"
	"dexTakerController/internal/healthcheck"
	"dexTakerController/internal/pretrade"
	"dexTakerController/internal/tradeflow"
)

var scenarios = []string{pretrade.TradeModeHedgefullSingleCollateral, pretrade.TradeModeHedgelessDoubleCollateral, tradesim.DepositScenario}

type quote struct {
	ID         string            `json:"quote_id"`
	Offer      string            `json:"offer_id"`
	Expires    time.Time         `json:"expires_at"`
	Executable bool              `json:"executable"`
	Route      *db.ResolvedRoute `json:"resolved_route"`
}

type simulation struct {
	Scenario  string
	Quote     quote
	Preflight pretrade.Report
	Venue     *venue
	Next      string
	ID        uint
	Status    db.TransactionStatus
	Refill    string
	Complete  bool
	Audit     *audit
	Error     string

	repo       *db.TransactionRepository
	controller http.Handler
	flow       *tradeflow.TradeFlow
	relay      *dexrelay.Worker
	release    *dexrelease.Worker
	health     *healthcheck.HealthChecker
}

func prepare(ctx context.Context, repo *db.TransactionRepository, scenario string) (*simulation, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(filepath.Dir(exe), "tradesim-quote"), scenario)
	cmd.Env = []string{"SIM_CASE=" + os.Getenv("SIM_CASE"), "SIM_PORT=" + os.Getenv("SIM_PORT"), "SIM_PASSWORD=" + os.Getenv("SIM_PASSWORD")}
	cmd.Stderr = os.Stderr
	payload, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("generate execution quote: %w", err)
	}
	s := &simulation{repo: repo, Scenario: scenario, Next: "start"}
	if err := json.Unmarshal(payload, &s.Quote); err != nil {
		return nil, err
	}
	r := s.Quote.Route
	mode := scenario
	if mode == tradesim.DepositScenario {
		mode = pretrade.TradeModeHedgelessDoubleCollateral
	}
	v := newVenue(scenario, s.Quote.Offer)
	if !s.Quote.Executable || s.Quote.ID == "" || r == nil || r.TradeMode != mode ||
		sats(r.SecurityDepositBTC) != v.deposit() || sats(r.BTCAmount) != tradesim.PrincipalSat ||
		r.FiatAmount != paymentCents/100 || r.Settlement != "onchain_hub" {
		return nil, fmt.Errorf("unexpected simulation quote: %s", payload)
	}
	s.Venue = v
	s.wire(repo)
	v.event("Unified API quoted %.8f BTC for €%.2f via SEPA", r.BTCAmount, r.FiatAmount)
	err = s.post(ctx, "/api/cex/pre-trade-check", map[string]string{"quote_id": s.Quote.ID, "dex": "hodlhodl", "payment_method": "SEPA"}, &s.Preflight)
	if err != nil {
		return nil, err
	}
	if !s.Preflight.OK || len(s.Preflight.Checks) == 0 {
		return nil, fmt.Errorf("pre-trade policy refused the fixture: %+v", s.Preflight.Checks)
	}
	v.event("Passed %d pre-trade checks against simulated accounts", len(s.Preflight.Checks))
	return s, nil
}

func (s *simulation) post(ctx context.Context, path string, body any, result any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(api.OperatorHeader, "simulation-operator")
	rec := httptest.NewRecorder()
	s.controller.ServeHTTP(rec, req)
	if rec.Code < 200 || rec.Code >= 300 {
		return fmt.Errorf("%s returned %d: %s", path, rec.Code, rec.Body)
	}
	return json.Unmarshal(rec.Body.Bytes(), result)
}

func (s *simulation) read(expected db.TransactionStatus, refill string) error {
	tx, err := s.repo.GetTransaction(s.ID)
	if err != nil {
		return err
	}
	s.Status, s.Refill, s.Complete = tx.Status, tx.BTCPoolRefillStatus, tx.TransactionComplete
	if s.Status != expected || s.Refill != refill || s.Complete {
		reason := ""
		if tx.StatusReason != nil {
			reason = *tx.StatusReason
		}
		return fmt.Errorf("transaction %d: got %s / %q (complete=%t), expected %s / %q. %s", s.ID, s.Status, s.Refill, s.Complete, expected, refill, reason)
	}
	return nil
}

func (s *simulation) start(ctx context.Context) error {
	var result tradeflow.Result
	body := map[string]string{"idempotency_key": s.Quote.ID, "quote_id": s.Quote.ID, "dex": "hodlhodl", "offer_id": s.Quote.Offer, "payment_method": "SEPA"}
	if err := s.post(ctx, "/api/cex/tradeflow", body, &result); err != nil {
		return err
	}
	s.ID = result.TransactionID
	if s.ID == 0 || result.SpotBuy == nil || result.Withdrawal == nil || s.Venue.full() != (result.Hedge != nil) {
		return errors.New("missing or unexpected trade receipts")
	}
	// The CEX already reports completion. An unconfirmed output must not
	// authorize the relay or count as a successful replacement purchase.
	s.Next = "confirm"
	if s.Venue.full() {
		s.relay.SimulationTick(ctx)
		return s.read(db.StatusCexCryptoWithdrawalInitiated, "")
	}
	s.flow.SimulationRefillTick(ctx)
	return s.read(db.StatusDexPositionTaken, "withdrawal_initiated")
}

// Each button drives a venue event or a real worker tick. No transaction state
// is written by the dashboard. Verify the persisted transition after each tick.
func (s *simulation) advance(ctx context.Context) error {
	v := s.Venue
	switch s.Next {
	case "start":
		return s.start(ctx)
	case "confirm":
		if err := v.confirm(); err != nil {
			return err
		}
		if v.full() {
			s.relay.SimulationTick(ctx)
			s.Next = "relay"
			return s.read(db.StatusCexCryptoWithdrawalArrived, "")
		}
		s.Next = "reserve"
		if v.deposit() > 0 {
			// Restore the miner fee before testing the separate deposit-return gate.
			return s.read(db.StatusDexPositionTaken, "withdrawal_initiated")
		}
		s.flow.SimulationRefillTick(ctx)
		if err := s.read(db.StatusDexPositionTaken, "needs_review"); err != nil {
			return err
		}
		if _, err := s.flow.ReconcilePoolRefill(ctx, s.ID); err == nil {
			return errors.New("refill accepted a short pool")
		}
		v.event("Refill blocked · pool is %d sat below target", initialPool-v.Balances.PoolSat)
		return nil
	case "relay":
		s.relay.SimulationTick(ctx)
		if err := s.read(db.StatusDexPositionTaken, ""); err != nil {
			return err
		}
		// Check before any periodic health check can mask a missed post-take close.
		if v.Calls.Close != 1 {
			return fmt.Errorf("expected one hedge close at the funded take, got %d", v.Calls.Close)
		}
		if v.fault != "close-failed" && (v.Balances.ShortSat != 0 || v.Balances.LockedCents != 0) {
			return errors.New("hedge exposure or locked margin remains after the simulated fill")
		}
		s.Next = "reserve"
		return nil
	case "reserve":
		if err := v.restoreFee(); err != nil {
			return err
		}
		s.Next = "receive"
		if v.full() {
			return s.read(db.StatusDexPositionTaken, "")
		}
		if v.deposit() > 0 {
			s.flow.SimulationRefillTick(ctx)
			return s.read(db.StatusDexPositionTaken, "awaiting_security_deposit")
		}
		if _, err := s.flow.ReconcilePoolRefill(ctx, s.ID); err != nil {
			return err
		}
		return s.read(db.StatusDexPositionTaken, "restored")
	case "receive":
		if err := v.receive(); err != nil {
			return err
		}
		if err := s.health.Run(ctx); err != nil {
			return err
		}
		if s.release.SimulationTick(ctx) || v.released {
			return errors.New("venue payment status alone authorized a release")
		}
		s.Next = "fiat"
		return s.read(db.StatusDexPositionTaken, s.Refill)
	case "fiat":
		if v.Balances.BankCents != paymentCents {
			return errors.New("payment missing")
		}
		var out struct {
			Queued bool `json:"release_enqueued"`
		}
		if err := s.post(ctx, fmt.Sprintf("/api/transactions/%d/confirm-fiat-received", s.ID), map[string]string{"note": "Verified simulated SEPA credit"}, &out); err != nil {
			return err
		}
		if !out.Queued {
			return errors.New("release was not enqueued")
		}
		v.event("Manual fiat confirmation recorded by simulation-operator")
		s.Next = "release"
		return s.read(db.StatusDexFiatHasArrived, s.Refill)
	case "release":
		if !s.release.SimulationTick(ctx) || !v.released {
			return errors.New("release worker did not release this escrow")
		}
		s.Next = "settle"
		if v.deposit() > 0 {
			s.Next = "refund"
			s.flow.SimulationRefillTick(ctx)
			if err := s.health.Run(ctx); err != nil {
				return err
			}
		}
		return s.read(db.StatusDexPositionReleased, s.Refill)
	case "refund":
		if err := v.refund(); err != nil {
			return err
		}
		s.flow.SimulationRefillTick(ctx)
		s.Next = "settle"
		return s.read(db.StatusDexPositionReleased, "restored")
	case "settle":
		if err := s.health.Run(ctx); err != nil {
			return err
		}
		tx, err := s.repo.GetTransaction(s.ID)
		if err != nil {
			return err
		}
		q, err := s.repo.LoadExecutionQuote(ctx, s.Quote.ID)
		if err != nil {
			return err
		}
		s.Status, s.Refill, s.Complete = tx.Status, tx.BTCPoolRefillStatus, tx.TransactionComplete
		s.Audit = s.reconcile(tx, q)
		if !s.Audit.Passed {
			return fmt.Errorf("settlement checks failed: %v", s.Audit.Failures)
		}
		r := v.Receipts
		credit := int64(paymentCents)
		debit := r.FilledCents + r.SpotFeeCents
		hedge := r.HedgePnLCents - r.OpenFeeCents - r.CloseFeeCents - r.FundingCents
		fees := valueCents(r.MinerSat + r.DexSat)
		inventory := int64(0)
		statement, err := s.repo.RecordSettlement(ctx, tx.ID, "simulation", db.SettlementInput{
			Reference: fmt.Sprintf("simulation-%d", tx.ID), FiatCredit: &credit, SpotDebit: &debit, HedgeNet: &hedge, OtherFees: &fees, InventoryNet: &inventory, Reconciled: true})
		if err != nil || statement.Net != s.Audit.BalanceDeltaCents {
			return fmt.Errorf("recorded settlement disagrees with balances: %d, %v", statement.Net, err)
		}
		v.event("Settlement verified against PostgreSQL receipts and account balances")
		s.Next = "done"
		return nil
	default:
		return errors.New("unknown simulation action")
	}
}

func (s *simulation) wire(repo *db.TransactionRepository) {
	s.repo = repo
	v := s.Venue
	s.flow = tradeflow.New(v, repo).WithTradeLimits(simulationLimits()).WithHedgelessExecution(v, v).WithChainConfirmationSource(v)
	s.relay = dexrelay.NewSimulationWorker(repo, v)
	s.release = dexrelease.NewWorker(repo, v)
	s.health = healthcheck.NewSimulationChecker(repo, s.flow, v)
	s.relay.OnTaken = s.health.AfterTake
	s.controller = api.NewServer("", repo).
		WithTradeFlow(s.flow).
		WithCexAccount(v.checker).
		WithManualFiatConfirmation(repo).
		WithDexRelease(s.release, "simulation").
		SimulationHandler()
}

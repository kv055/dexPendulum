package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"commons/apierror"
	"dexTakerController/internal/db"
	"dexTakerController/internal/healthcheck"
	"dexTakerController/internal/tradeflow"
)

const maxReviewNoteLen = 500

// parkedTradeStore records operator decisions about parked trades (satisfied by
// *db.TransactionRepository).
type parkedTradeStore interface {
	GetTransaction(uint) (*db.Transaction, error)
	ResumeRelease(ctx context.Context, snapshot *db.Transaction, operator, note string) (*db.Transaction, error)
	CloseParkedTrade(ctx context.Context, snapshot *db.Transaction, operator, note string) (*db.Transaction, error)
}

// hedgeVerifier proves read-only that a trade has no futures exposure left
// (satisfied by *healthcheck.HealthChecker).
type hedgeVerifier interface {
	VerifyHedgeFlat(context.Context, *db.Transaction) error
}

// WithParkedTrades wires the operator actions for trades parked for review.
// Without it the endpoint answers 503.
func (s *Server) WithParkedTrades(store parkedTradeStore, hedge hedgeVerifier) *Server {
	s.parkedTrades = store
	s.hedgeVerifier = hedge
	return s
}

// refillRetrier restarts a parked replacement purchase (satisfied by
// *tradeflow.TradeFlow).
type refillRetrier interface {
	RetryPoolRefill(ctx context.Context, transactionID uint, operator, note string) (*db.Transaction, error)
}

type resolveReviewRequest struct {
	Action    string `json:"action"`
	Confirmed bool   `json:"confirmed"`
	Note      string `json:"note"`
}

type resolveReviewResponse struct {
	TransactionID  uint   `json:"transaction_id"`
	Action         string `json:"action"`
	PreviousStatus string `json:"previous_status"`
	Status         string `json:"status"`
	Complete       bool   `json:"transaction_complete"`
	ReleaseQueued  bool   `json:"release_enqueued"`
	Operator       string `json:"operator"`
	Message        string `json:"message"`
}

// handleResolveReview is the operator's way out of a parked trade: hand a paid
// trade back to the release worker, hand a pool refill that bought nothing back
// to the refill worker, or close a trade that was settled by hand.
func (s *Server) handleResolveReview(w http.ResponseWriter, r *http.Request) {
	if s.parkedTrades == nil || s.hedgeVerifier == nil || s.internalSecret == "" {
		writeError(w, http.StatusServiceUnavailable, apierror.New(apierror.CodeUnavailable, "Parked trades cannot be resolved: authenticated trade storage is not available."))
		return
	}
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil || id == 0 {
		writeError(w, http.StatusBadRequest, apierror.New("invalid_request", "invalid transaction id"))
		return
	}
	operator := operatorFromRequest(r)
	if operator == "" {
		writeError(w, http.StatusBadRequest, apierror.New("operator_missing",
			"The request carries no operator identity, so the decision can't be attributed. Send it from the dashboard."))
		return
	}
	var body resolveReviewRequest
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, apierror.New("invalid_request", "invalid JSON body"))
		return
	}
	note := strings.TrimSpace(body.Note)
	switch {
	case body.Action != db.ReviewResumeRelease && body.Action != db.ReviewRetryRefill && body.Action != db.ReviewClose:
		err = apierror.Newf("invalid_request", "action must be %s, %s or %s", db.ReviewResumeRelease, db.ReviewRetryRefill, db.ReviewClose)
	case !body.Confirmed:
		err = apierror.New("not_confirmed", "Confirm that you checked the venue, exchange and wallet first.")
	case len(note) > maxReviewNoteLen:
		err = apierror.Newf("invalid_request", "note must be at most %d characters", maxReviewNoteLen)
	case body.Action == db.ReviewClose && note == "":
		err = apierror.New("note_required", "Describe how the trade was settled.")
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if body.Action == db.ReviewResumeRelease && s.dexRelease == nil {
		writeError(w, http.StatusServiceUnavailable, apierror.New(apierror.CodeUnavailable, "The release worker is not running in this Taker Controller."))
		return
	}

	refill, ok := s.tradeFlow.(refillRetrier)
	if body.Action == db.ReviewRetryRefill && !ok {
		writeError(w, http.StatusServiceUnavailable, apierror.New(apierror.CodeUnavailable, "The refill worker is not running in this Taker Controller."))
		return
	}

	tx, err := s.parkedTrades.GetTransaction(uint(id))
	if err != nil {
		if strings.Contains(err.Error(), "transaction not found") {
			writeError(w, http.StatusNotFound, apierror.Newf(apierror.CodeNotFound, "transaction %d not found", id))
			return
		}
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	previous := string(tx.Status)
	switch body.Action {
	case db.ReviewResumeRelease:
		tx, err = s.parkedTrades.ResumeRelease(r.Context(), tx, operator, note)
	case db.ReviewRetryRefill:
		check, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		tx, err = refill.RetryPoolRefill(check, tx.ID, operator, note)
	default:
		tx, err = s.closeParkedTrade(r.Context(), tx, operator, note)
	}
	if err != nil {
		log.Printf("AUDIT parked trade %s rejected: tx=%d operator=%q status=%s reason=%v", body.Action, id, operator, previous, err)
		writeReviewError(w, uint(id), err)
		return
	}

	resp := resolveReviewResponse{
		TransactionID: tx.ID, Action: body.Action, PreviousStatus: previous, Status: string(tx.Status),
		Complete: tx.TransactionComplete, Operator: operator,
	}
	switch {
	case body.Action == db.ReviewClose:
		resp.Message = "Trade closed. Record its settlement statement to allow new trades."
	case body.Action == db.ReviewRetryRefill:
		resp.Message = "The refill worker continues within a minute. It buys only within the price you approved for this trade."
	case tx.Status != db.StatusDexFiatHasArrived:
		resp.Message = "The recorded fiat evidence is not valid any more. The trade waits for fiat again: check your account, then confirm the fiat to release the BTC."
	default:
		resp.ReleaseQueued = s.dexRelease.Enqueue(tx.ID)
		resp.Message = "The release worker tries again now."
		if !resp.ReleaseQueued {
			resp.Message = "The release queue is full. The release worker picks the trade up on its next sweep."
		}
	}
	log.Printf("AUDIT parked trade %s: tx=%d operator=%q previous_status=%s new_status=%s complete=%t release_enqueued=%t note=%q",
		body.Action, tx.ID, operator, previous, tx.Status, tx.TransactionComplete, resp.ReleaseQueued, note)
	writeJSON(w, http.StatusOK, resp)
}

// closeParkedTrade checks the hedge before the trade leaves supervision. The
// store rejects the snapshot if the trade changed after this check.
func (s *Server) closeParkedTrade(ctx context.Context, tx *db.Transaction, operator, note string) (*db.Transaction, error) {
	if !db.ParkedForReview(tx) {
		return nil, db.ErrNotParked
	}
	check, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := s.hedgeVerifier.VerifyHedgeFlat(check, tx); err != nil {
		return nil, err
	}
	return s.parkedTrades.CloseParkedTrade(ctx, tx, operator, note)
}

func writeReviewError(w http.ResponseWriter, id uint, err error) {
	code, message := "", ""
	switch {
	case errors.Is(err, db.ErrNotParked):
		code, message = "not_parked", "This trade is not parked for review. Its workers still handle it, or it is already closed."
	case errors.Is(err, db.ErrNotResumable):
		code, message = "not_resumable", "This trade has no paid release to resume. If you settled it by hand, close it instead."
	case errors.Is(err, tradeflow.ErrRefillNotRetryable):
		code, message = "refill_not_retryable", "The refill can't be retried: "+strings.TrimPrefix(err.Error(), tradeflow.ErrRefillNotRetryable.Error()+": ")+"."
	case errors.Is(err, db.ErrTradeStillActive):
		code, message = "still_active", "This trade can't be closed yet: "+strings.TrimPrefix(err.Error(), db.ErrTradeStillActive.Error()+": ")+"."
	case errors.Is(err, healthcheck.ErrHedgeNotFlat):
		code, message = "hedge_open", "Close the hedge on the exchange first: "+strings.TrimPrefix(err.Error(), healthcheck.ErrHedgeNotFlat.Error()+": ")+"."
	case errors.Is(err, db.ErrExecutionBusy):
		code, message = "busy", "Another trade step is running. Try again in a minute."
	case errors.Is(err, db.ErrStaleTransaction):
		code, message = "changed", "The trade changed while it was checked. Reload it and try again."
	default:
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	writeError(w, http.StatusConflict, apierror.New(code, message))
}

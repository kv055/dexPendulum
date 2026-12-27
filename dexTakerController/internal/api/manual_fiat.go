package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"commons/apierror"
	"dexTakerController/internal/db"
)

// OperatorHeader carries the dashboard login name. dexMonitor sets it after its
// session gate; the taker trusts it only behind the X-Internal-Secret gate.
const OperatorHeader = "X-Dashboard-Operator"

const maxManualFiatNoteLen = 500

// manualFiatConfirmer advances a waiting bid to DexFiatHasArrived (satisfied by
// *db.TransactionRepository).
type manualFiatConfirmer interface {
	ConfirmFiatReceivedManually(ctx context.Context, id uint, evidence db.ManualFiatEvidence) (*db.Transaction, error)
}

// preTradeSettingsBackend persists the pre-trade operator switches (satisfied
// by *db.PreTradeSettingsRepository).
type preTradeSettingsBackend interface {
	Get(context.Context) (db.PreTradeSettings, error)
	SetRequirePaymentNotifications(context.Context, bool) (db.PreTradeSettings, error)
}

// WithManualFiatConfirmation wires the operator "fiat received" action.
// Without it the endpoint answers 503.
func (s *Server) WithManualFiatConfirmation(confirmer manualFiatConfirmer) *Server {
	s.manualFiat = confirmer
	return s
}

// WithPreTradeSettings wires the pre-trade settings endpoint.
func (s *Server) WithPreTradeSettings(repo preTradeSettingsBackend) *Server {
	s.preTradeSettings = repo
	return s
}

type manualFiatRequest struct {
	Note string `json:"note"`
}

type manualFiatResponse struct {
	Status         string `json:"status"`
	TransactionID  uint   `json:"transaction_id"`
	ReleaseQueued  bool   `json:"release_enqueued"`
	Operator       string `json:"operator"`
	ConfirmedAt    string `json:"confirmed_at"`
	Message        string `json:"message"`
	PreviousStatus string `json:"previous_status"`
}

func operatorFromRequest(r *http.Request) string {
	name := strings.TrimSpace(r.Header.Get(OperatorHeader))
	if strings.EqualFold(name, "unknown") {
		return ""
	}
	if len(name) > 128 {
		name = name[:128]
	}
	return name
}

// handleConfirmFiatReceived is the operator's manual substitute for a matched
// payment notification: it moves a DexPositionTaken bid to DexFiatHasArrived
// with operator_manual evidence and hands it to the same release worker the
// fiat-controller webhook uses.
func (s *Server) handleConfirmFiatReceived(w http.ResponseWriter, r *http.Request) {
	if s.manualFiat == nil || s.dexRelease == nil {
		writeError(w, http.StatusServiceUnavailable, apierror.New(apierror.CodeUnavailable,
			"Manual fiat confirmation is not available: the release worker is not running in this Taker Controller."))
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
			"The request carries no operator identity, so the confirmation can't be attributed. Send it from the dashboard."))
		return
	}
	var body manualFiatRequest
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, apierror.New("invalid_request", "invalid JSON body"))
			return
		}
	}
	note := strings.TrimSpace(body.Note)
	if len(note) > maxManualFiatNoteLen {
		writeError(w, http.StatusBadRequest, apierror.Newf("invalid_request", "note must be at most %d characters", maxManualFiatNoteLen))
		return
	}

	confirmedAt := time.Now().UTC()
	tx, err := s.manualFiat.ConfirmFiatReceivedManually(r.Context(), uint(id), db.ManualFiatEvidence{
		Operator: operator, Timestamp: confirmedAt, Note: note,
	})
	switch {
	case errors.Is(err, db.ErrManualFiatNotFound):
		writeError(w, http.StatusNotFound, apierror.Newf(apierror.CodeNotFound, "transaction %d not found", id))
		return
	case errors.Is(err, db.ErrManualFiatAlreadyConfirmed):
		log.Printf("AUDIT manual fiat confirmation rejected: tx=%d operator=%q reason=already_confirmed status=%s", id, operator, statusOf(tx))
		writeError(w, http.StatusConflict, apierror.Newf("already_confirmed",
			"Fiat arrival for transaction %d is already confirmed (status %s); the release is handled by the release worker.", id, statusOf(tx)))
		return
	case errors.Is(err, db.ErrInvalidFiatEvidence):
		writeError(w, http.StatusConflict, apierror.New("receiving_account_changed", "Cannot confirm fiat. Verify the original receiving account and payment method."))
		return
	case errors.Is(err, db.ErrManualFiatWrongStatus):
		log.Printf("AUDIT manual fiat confirmation rejected: tx=%d operator=%q reason=wrong_status status=%s", id, operator, statusOf(tx))
		writeError(w, http.StatusConflict, apierror.Newf("invalid_status",
			"Transaction %d is in status %s; fiat can only be confirmed manually for an open bid in DexPositionTaken.", id, statusOf(tx)))
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	queued := s.dexRelease.Enqueue(tx.ID)
	log.Printf("AUDIT manual fiat confirmation: tx=%d operator=%q previous_status=%s new_status=%s release_enqueued=%t note=%q",
		tx.ID, operator, db.StatusDexPositionTaken, tx.Status, queued, note)
	resp := manualFiatResponse{
		Status:         "accepted",
		TransactionID:  tx.ID,
		ReleaseQueued:  queued,
		Operator:       operator,
		ConfirmedAt:    confirmedAt.Format(time.RFC3339),
		PreviousStatus: string(db.StatusDexPositionTaken),
		Message:        "Fiat marked as received; the release worker will release the BTC.",
	}
	if !queued {
		resp.Message = "Fiat marked as received, but the release queue is full. The transaction stays in DexFiatHasArrived; retry the release or check the release worker."
	}
	writeJSON(w, http.StatusAccepted, resp)
}

func statusOf(tx *db.Transaction) string {
	if tx == nil {
		return "unknown"
	}
	return string(tx.Status)
}

type preTradeSettingsUpdate struct {
	RequirePaymentNotifications *bool `json:"require_payment_notifications"`
}

func (s *Server) handlePreTradeSettings(w http.ResponseWriter, r *http.Request) {
	if s.preTradeSettings == nil {
		writeError(w, http.StatusServiceUnavailable, apierror.New(apierror.CodeUnavailable, "pre-trade settings are not configured"))
		return
	}
	if r.Method == http.MethodGet {
		settings, err := s.preTradeSettings.Get(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, settings)
		return
	}
	var req preTradeSettingsUpdate
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, apierror.New("invalid_request", "invalid JSON body"))
		return
	}
	if req.RequirePaymentNotifications == nil {
		writeError(w, http.StatusBadRequest, apierror.New("invalid_request", "require_payment_notifications is required"))
		return
	}
	updated, err := s.preTradeSettings.SetRequirePaymentNotifications(r.Context(), *req.RequirePaymentNotifications)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("save pre-trade settings: %w", err))
		return
	}
	operator := operatorFromRequest(r)
	if operator == "" {
		operator = "unknown"
	}
	log.Printf("AUDIT pre-trade settings changed: require_payment_notifications=%t operator=%q",
		updated.RequirePaymentNotifications, operator)
	writeJSON(w, http.StatusOK, updated)
}

package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"dexTakerController/internal/db"
)

func (s *Server) handleSettlement(w http.ResponseWriter, r *http.Request) {
	repo := s.currentRepo()
	if repo == nil || s.internalSecret == "" {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("authenticated settlement storage unavailable"))
		return
	}
	operator := operatorFromRequest(r)
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	var input db.SettlementInput
	if err != nil || id == 0 || operator == "" || decodeJSONBody(r, &input) != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("require transaction, operator and settlement entries"))
		return
	}
	statement, err := repo.RecordSettlement(r.Context(), uint(id), operator, input)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, statement)
}

func (s *Server) handleRecovery(w http.ResponseWriter, r *http.Request) {
	repo := s.currentRepo()
	inspector, ok := s.tradeFlow.(interface {
		InspectRecovery(context.Context, *db.Transaction) []string
	})
	if !ok || repo == nil || s.internalSecret == "" {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("recovery inspection unavailable"))
		return
	}
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil || id == 0 || operatorFromRequest(r) == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("require transaction and operator"))
		return
	}
	tx, err := repo.GetTransaction(uint(id))
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"transaction_id": tx.ID, "status": tx.Status, "observations": inspector.InspectRecovery(r.Context(), tx)})
}

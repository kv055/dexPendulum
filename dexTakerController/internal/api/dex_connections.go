package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexconnections"
)

// WithDexConnections wires the per-payment-method DEX connection overview.
func (s *Server) WithDexConnections(svc *dexconnections.Service) *Server {
	s.dexConnections = svc
	return s
}

type hodlhodlInstructionCreateRequest struct {
	PaymentMethodName       string `json:"payment_method_name"`
	HodlHodlPaymentMethodID string `json:"hodlhodl_payment_method_id"`
	Name                    string `json:"name"`
	Details                 string `json:"details"`
}

type hodlhodlInstructionMappingRequest struct {
	PaymentMethodName     string `json:"payment_method_name"`
	HodlHodlInstructionID string `json:"hodlhodl_instruction_id"`
}

// handleDexConnections reports, for each linked payment method, which DEXes
// know which of our payout details to give the buyer.
func (s *Server) handleDexConnections(w http.ResponseWriter, r *http.Request) {
	if s.dexConnections == nil {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("DEX connections are not configured"))
		return
	}
	report, err := s.dexConnections.Report(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// handleHodlHodlInstructionMapping links a HodlHodl payment instruction to a
// linked payment method after checking it exists and matches the method.
func (s *Server) handleHodlHodlInstructionMapping(w http.ResponseWriter, r *http.Request) {
	repo := s.currentRepo()
	if repo == nil || s.dexConnections == nil {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("DEX connections are not configured"))
		return
	}
	var req hodlhodlInstructionMappingRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	method, err := linkedPaymentMethod(r, repo, req.PaymentMethodName)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	row, err := s.dexConnections.LinkHodlHodl(r.Context(), repo, *method, req.HodlHodlInstructionID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

// handleHodlHodlInstructionCreate saves a new payout instruction on the
// operator's HodlHodl account and links it to the payment method.
func (s *Server) handleHodlHodlInstructionCreate(w http.ResponseWriter, r *http.Request) {
	repo := s.currentRepo()
	if repo == nil || s.dexConnections == nil {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("DEX connections are not configured"))
		return
	}
	var req hodlhodlInstructionCreateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	method, err := linkedPaymentMethod(r, repo, req.PaymentMethodName)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	row, err := s.dexConnections.CreateHodlHodlInstruction(r.Context(), repo, *method, req.HodlHodlPaymentMethodID, req.Name, req.Details)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func linkedPaymentMethod(r *http.Request, repo *db.TransactionRepository, name string) (*db.LinkedPaymentMethod, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("payment_method_name is required")
	}
	methods, err := repo.ListLinkedPaymentMethods(r.Context())
	if err != nil {
		return nil, err
	}
	for i := range methods {
		if strings.EqualFold(methods[i].Name, name) {
			return &methods[i], nil
		}
	}
	return nil, fmt.Errorf("payment method %q is not active and linked to a receiving account", name)
}

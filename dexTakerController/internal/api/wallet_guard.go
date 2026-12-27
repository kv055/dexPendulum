package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
)

// Manual spending is independent of the live trading switch. Zero or invalid
// caps disable it, including ad-hoc transfers when no database is connected.
func (s *Server) guardWallet(w http.ResponseWriter, r *http.Request, principal, rate int64) (func(), int64) {
	maxSpend, e1 := strconv.ParseInt(os.Getenv("MAX_MANUAL_WALLET_SATS"), 10, 64)
	maxRate, e2 := strconv.ParseInt(os.Getenv("MAX_MANUAL_FEE_SAT_VBYTE"), 10, 64)
	if e1 != nil || maxSpend <= 0 || maxSpend > 2100000000000000 || principal < 0 || principal > maxSpend ||
		rate < 0 || rate > 0 && (e2 != nil || maxRate <= 0 || rate > maxRate) {
		writeError(w, http.StatusForbidden, fmt.Errorf("manual wallet operation disabled or above spending or fee limits"))
		return nil, 0
	}
	guard := s.currentRepo().BeginWalletOperation
	if s.walletGuard != nil {
		guard = s.walletGuard
	}
	unlock, err := guard(r.Context())
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return nil, 0
	}
	return unlock, maxSpend
}

type walletGuardFunc func(context.Context) (func(), error)

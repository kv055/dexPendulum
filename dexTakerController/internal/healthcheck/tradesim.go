//go:build tradesim

package healthcheck

import "dexTakerController/internal/db"

func NewSimulationChecker(repo *db.TransactionRepository, recoverer TradeflowRecoverer, venue interface {
	hodlPositionSource
	hedgeCloseSource
}) *HealthChecker {
	h := NewHealthChecker(repo, nil, nil, recoverer)
	h.recoveryGracePeriod = 0 // The simulator only ticks after the request finishes.
	h.hodlhodl = venue
	h.hedge = venue
	return h
}

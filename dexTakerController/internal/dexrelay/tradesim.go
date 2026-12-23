//go:build tradesim

package dexrelay

import (
	"context"
	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
)

type simulationVenue interface {
	offerTaker
	cexaccount.FundingSource
	dexaccount.LNDRelay
	GetWithdrawalStatus(context.Context, string, string, string) (*cexaccount.WithdrawalStatus, error)
}

func NewSimulationWorker(repo *db.TransactionRepository, venue simulationVenue) *Worker {
	return &Worker{repo: repo, cex: venue, btc: venue, taker: venue, lnd: venue, satPerVb: dexaccount.DefaultSatPerVbyte()}
}

func (w *Worker) SimulationTick(ctx context.Context) { w.runOnce(ctx) }

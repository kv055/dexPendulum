//go:build tradesim

package dexrelease

import "context"

// SimulationTick consumes a real queued job without a background goroutine.
func (w *Worker) SimulationTick(ctx context.Context) bool {
	select {
	case id := <-w.jobs:
		w.process(ctx, id)
		return true
	default:
		return false
	}
}

// SimulationSweep rebuilds the queue from PostgreSQL after a restart.
func (w *Worker) SimulationSweep(ctx context.Context) { w.sweep(ctx) }

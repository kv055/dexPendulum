//go:build tradesim

package api

import "net/http"

// SimulationHandler is only invoked in process, never bound to a listener.
func (s *Server) SimulationHandler() http.Handler {
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	return mux
}

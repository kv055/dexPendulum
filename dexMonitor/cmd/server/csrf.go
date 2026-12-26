package main

import (
	"encoding/json"
	"net/http"
)

// sameOriginMutationGuard rejects cross-origin and cross-subdomain browser
// mutations using Go's stdlib http.CrossOriginProtection (Fetch Metadata
// Sec-Fetch-Site + Origin vs Host check). Requests without Origin and
// Sec-Fetch-Site headers (e.g. non-browser clients and unit tests) remain
// allowed; publicEdition bypasses this guard for its unauthenticated analytics
// POST routes.
func sameOriginMutationGuard(next http.Handler) http.Handler {
	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeCSRFRejected(w, "cross-origin request blocked")
	}))
	protected := protection.Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if publicEdition {
			next.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func writeCSRFRejected(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": "csrf_rejected"})
}

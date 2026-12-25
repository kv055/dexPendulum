package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// sameOriginMutationGuard rejects cross-origin and cross-subdomain browser
// mutations (POST, PUT, PATCH, DELETE) before session handlers execute.
// SameSite=Lax cookies alone do not protect against same-site subdomain attacks.
// Requests without Origin and Sec-Fetch-Site headers (e.g. non-browser clients
// and unit tests) remain allowed; publicEdition bypasses this guard for its
// unauthenticated analytics POST routes.
func sameOriginMutationGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if publicEdition || !isMutatingMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		if secFetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); secFetchSite != "" {
			if secFetchSite != "same-origin" && secFetchSite != "none" {
				writeCSRFRejected(w, "cross-origin request blocked")
				return
			}
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			parsed, err := url.Parse(origin)
			if err != nil || parsed.Host == "" || !originMatchesRequestHost(parsed, r.Host) {
				writeCSRFRejected(w, "origin does not match host")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func originMatchesRequestHost(origin *url.URL, reqHost string) bool {
	reqHost = strings.TrimSpace(reqHost)
	if reqHost == "" {
		return false
	}
	if strings.EqualFold(origin.Host, reqHost) {
		return true
	}
	return strings.EqualFold(stripDefaultPort(origin.Scheme, origin.Host), stripDefaultPort(origin.Scheme, reqHost))
}

func stripDefaultPort(scheme, hostport string) string {
	switch strings.ToLower(scheme) {
	case "https":
		return strings.TrimSuffix(hostport, ":443")
	case "http":
		return strings.TrimSuffix(hostport, ":80")
	default:
		return hostport
	}
}

func writeCSRFRejected(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": "csrf_rejected"})
}

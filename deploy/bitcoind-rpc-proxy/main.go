package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
)

const (
	maxResponseBytes = 32 << 20
	maxRequestBytes  = 4 << 20
	maxAttempts      = 4
)

func proxyHandler(upstream string, client *http.Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
		if err != nil || int64(len(body)) > maxRequestBytes {
			http.Error(w, "invalid request body", http.StatusRequestEntityTooLarge)
			return
		}
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			req, err := http.NewRequestWithContext(r.Context(), r.Method, upstream, bytes.NewReader(body))
			if err == nil {
				req.Header = r.Header.Clone()
				resp, requestErr := client.Do(req)
				if requestErr == nil {
					data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
					closeErr := resp.Body.Close()
					if readErr == nil && closeErr == nil && len(data) <= maxResponseBytes {
						for k, values := range resp.Header {
							for _, v := range values {
								w.Header().Add(k, v)
							}
						}
						w.WriteHeader(resp.StatusCode)
						_, _ = w.Write(data)
						return
					}
					err = fmt.Errorf("read upstream response: %w", firstErr(readErr, closeErr))
				} else {
					err = requestErr
				}
			}
			if attempt < maxAttempts {
				log.Printf("upstream attempt %d/%d failed: %v", attempt, maxAttempts, err)
				select {
				case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
				case <-r.Context().Done():
					http.Error(w, r.Context().Err().Error(), http.StatusGatewayTimeout)
					return
				}
			}
		}
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	})
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

func main() {
	upstream := os.Getenv("UPSTREAM_URL")
	socksAddr := os.Getenv("TOR_SOCKS_ADDR")
	dialer, err := proxy.SOCKS5("tcp", socksAddr, nil, &net.Dialer{Timeout: 10 * time.Second})
	if err != nil {
		log.Fatal(err)
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		log.Fatal("SOCKS dialer does not support probe deadlines")
	}
	client := &http.Client{
		Timeout:       3 * time.Minute,
		Transport:     &http.Transport{DisableKeepAlives: true, DialContext: contextDialer.DialContext},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	go serveReadiness(upstream, client)
	log.Printf("proxying Bitcoin RPC via %s to %s", socksAddr, upstream)
	log.Fatal(http.ListenAndServe(":8332", proxyHandler(upstream, client)))
}

// Keep probes separate from the RPC listener. A scrape only reads cached state.
func serveReadiness(upstream string, client *http.Client) {
	var ready atomic.Bool
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			ready.Store(probeRPC(upstream, client, os.Getenv("RPC_PROBE_USER"), os.Getenv("RPC_PROBE_PASSWORD")))
			<-ticker.C
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "Bitcoin RPC unavailable", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		up := 0
		if ready.Load() {
			up = 1
		}
		fmt.Fprintf(w, "# TYPE dex_bitcoind_rpc_up gauge\ndex_bitcoind_rpc_up %d\n", up)
	})
	server := &http.Server{Addr: ":9332", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func probeRPC(upstream string, client *http.Client, user, password string) bool {
	if user == "" || password == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream, strings.NewReader(`{"id":"readiness","method":"getblockchaininfo","params":[]}`))
	if err != nil {
		return false
	}
	req.SetBasicAuth(user, password)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var reply struct {
		Result struct{ Chain string }
		Error  any
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply) == nil && reply.Error == nil && reply.Result.Chain == "main"
}

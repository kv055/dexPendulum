//go:build tradesim

package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"commons/tradesim"
	"dexTakerController/internal/db"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//go:embed index.html
var dashboard []byte

type lab struct {
	mu      sync.Mutex
	repo    *db.TransactionRepository
	run     *simulation
	version int
}
type action struct {
	Action, Scenario string
	Version          int
}

func (l *lab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	if r.URL.Path == "/" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(dashboard)
		return
	}
	if r.URL.Path != "/api/simulation" || (r.Method != "POST" && r.Method != "GET") {
		http.NotFound(w, r)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "POST" {
		var a action
		if r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&a) != nil {
			http.Error(w, "invalid action", http.StatusBadRequest)
			return
		}
		if a.Version != l.version {
			http.Error(w, "stale action", http.StatusConflict)
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		defer cancel()
		switch {
		case a.Action == "quote" && (l.run == nil || l.run.Next == "done" || l.run.Next == "start"):
			if !slices.Contains(scenarios, a.Scenario) {
				http.Error(w, "invalid scenario", 400)
				return
			}
			run, err := prepare(ctx, l.repo, a.Scenario)
			if err != nil {
				http.Error(w, err.Error(), 422)
				return
			}
			l.run = run
		case l.run != nil && a.Action == l.run.Next && a.Action != "done" && a.Action != "failed":
			if a.Action == "start" && !time.Now().Before(l.run.Quote.Expires) {
				http.Error(w, "Quote expired. Refresh the quote.", 409)
				return
			}
			if err := l.run.advance(ctx); err != nil {
				l.run.Error = err.Error()
				l.run.Next = "failed"
			}
		default:
			http.Error(w, "action out of sequence", 409)
			return
		}
		l.version++
	}
	json.NewEncoder(w).Encode(map[string]any{"Version": l.version, "Run": l.run})
}

// Exercise exactly the dashboard transport, including stale and premature actions.
func (l *lab) check() error {
	for _, scenario := range scenarios {
		for step := 0; step < 15; step++ {
			name := "quote"
			if step > 0 {
				name = l.run.Next
			}
			send := func(name string, version int) *httptest.ResponseRecorder {
				payload, _ := json.Marshal(action{Action: name, Scenario: scenario, Version: version})
				req := httptest.NewRequest(http.MethodPost, "/api/simulation", strings.NewReader(string(payload)))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				l.ServeHTTP(rec, req)
				return rec
			}
			version := l.version
			if name == "start" && send("fiat", version).Code != 409 {
				return errors.New("premature fiat confirmation accepted")
			}
			rec := send(name, version)
			if rec.Code != 200 {
				return fmt.Errorf("%s %s: %d %s", scenario, name, rec.Code, rec.Body)
			}
			if send(name, version).Code != 409 {
				return errors.New("stale action accepted")
			}
			if l.run.Error != "" {
				return fmt.Errorf("%s %s: %s", scenario, name, l.run.Error)
			}
			if l.run.Next == "done" {
				break
			}
		}
		if l.run.Audit == nil || !l.run.Audit.Passed {
			return fmt.Errorf("%s did not reconcile", scenario)
		}
		if err := l.run.checkDiscrepancies(); err != nil {
			return err
		}
		a := l.run.Audit
		fmt.Printf("PASS %s · trade %d · %d checks · fees €%.2f · realized €%.2f · balance change €%.2f\n", scenario, l.run.ID, len(a.Checks), euros(a.FeesCents), euros(a.RealizedCents), euros(a.BalanceDeltaCents))
	}
	return nil
}

func connect() (*gorm.DB, *db.TransactionRepository) {
	// The crash child writes only the venue snapshot to stdout. GORM's
	// default logger can otherwise corrupt it with slow query warnings.
	sqlLog := logger.New(log.New(os.Stderr, "", log.LstdFlags), logger.Config{
		SlowThreshold: 200 * time.Millisecond, LogLevel: logger.Warn, ParameterizedQueries: true,
	})
	conn, err := gorm.Open(postgres.Open(tradesim.DatabaseURL()), &gorm.Config{Logger: sqlLog})
	if err != nil {
		log.Fatal(err)
	}
	repo := db.NewTransactionRepository(conn).WithTradeLimits(simulationLimits())
	return conn, repo
}
func main() {
	if len(os.Args) == 2 && os.Args[1] == "--list-failures" {
		fmt.Println(strings.Join(failures, " "))
		return
	}
	conn, repo := connect()
	if len(os.Args) == 3 && os.Args[1] == "--failure" {
		if err := runFailure(conn, repo, os.Args[2]); err != nil {
			log.Fatal(os.Args[2], ": ", err)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--crash-after-fill" {
		crashChild(repo)
		return
	}
	l := &lab{repo: repo}
	if len(os.Args) == 2 && os.Args[1] == "--check" {
		if err := l.check(); err != nil {
			log.Fatal(err)
		}
		return
	}
	const addr = "127.0.0.1:8787"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr || r.Header.Get("Origin") != "" && r.Header.Get("Origin") != "http://"+addr {
			http.Error(w, "local requests only", 403)
			return
		}
		l.ServeHTTP(w, r)
	})
	server := &http.Server{
		Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 40 * time.Second,
	}
	log.Printf("Simulation only · http://%s · Ctrl+C removes the disposable database", addr)
	log.Fatal(server.ListenAndServe())
}

func simulationLimits() db.TradeLimits {
	return db.TradeLimits{Enabled: true, MinProfitMinor: 1, MaxTradeLossCents: 100, MaxDailyLossCents: 200, MaxBTC: .02, MaxTrades24h: 100}
}

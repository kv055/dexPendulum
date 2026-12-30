package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// setRetryDelay overrides a retry wait for one test (TestMain zeroes them).
func setRetryDelay(t *testing.T, delay *time.Duration, d time.Duration) {
	t.Helper()
	old := *delay
	*delay = d
	t.Cleanup(func() { *delay = old })
}

const robosatsOneOffer = `[{"id": 7, "price": 60000, "premium": 0, "amount": 600,
	"min_amount": 0, "max_amount": 0, "payment_method": "SEPA", "bond_size": 3}]`

// --- RoboSats ---

// A Tor failure that clears up by the retry must leave the market complete.
func TestFetchRobosatsRetriesTransportFailureOnce(t *testing.T) {
	var flakyHits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "flaky.test" && flakyHits.Add(1) == 1 {
			return nil, errors.New("socks connect: general SOCKS server failure")
		}
		return jsonResponse(http.StatusOK, robosatsOneOffer), nil
	})}

	result := fetchRobosatsCurrencyFrom(context.Background(), "ask", "EUR", 60000, client, []robosatsCoordinator{
		{Alias: "ammanaya", Onion: "http://flaky.test"},
		{Alias: "bazaar", Onion: "http://ok.test"},
	})
	if result == nil || result.status() != fetchStatusComplete {
		t.Fatalf("result = %+v, want complete after a successful retry", result)
	}
	if len(result.Offers) != 2 {
		t.Fatalf("offers = %d, want one from each coordinator", len(result.Offers))
	}
	if flakyHits.Load() != 2 {
		t.Fatalf("flaky coordinator hits = %d, want 2", flakyHits.Load())
	}
}

func TestFetchRobosatsRetriesOnlyOnce(t *testing.T) {
	var downHits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "down.test" {
			downHits.Add(1)
			return nil, errors.New("context deadline exceeded (Client.Timeout exceeded while awaiting headers)")
		}
		return jsonResponse(http.StatusOK, robosatsOneOffer), nil
	})}

	result := fetchRobosatsCurrencyFrom(context.Background(), "ask", "EUR", 60000, client, []robosatsCoordinator{
		{Alias: "lake", Onion: "http://down.test"},
		{Alias: "bazaar", Onion: "http://ok.test"},
	})
	if result == nil || result.status() != fetchStatusIncomplete {
		t.Fatalf("result = %+v, want incomplete while a coordinator stays down", result)
	}
	if downHits.Load() != 2 {
		t.Fatalf("down coordinator hits = %d, want 2", downHits.Load())
	}
}

// The retry runs after the other coordinators and no sooner than the delay.
func TestFetchRobosatsRetryWaitsAfterOtherCoordinators(t *testing.T) {
	const delay = 80 * time.Millisecond
	setRetryDelay(t, &robosatsRetryDelay, delay)

	var mu sync.Mutex
	var hosts []string
	var failedAt, retriedAt time.Time
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		hosts = append(hosts, req.URL.Host)
		if req.URL.Host == "flaky.test" {
			if failedAt.IsZero() {
				failedAt = time.Now()
				return nil, errors.New("EOF")
			}
			retriedAt = time.Now()
		}
		return jsonResponse(http.StatusOK, robosatsOneOffer), nil
	})}

	result := fetchRobosatsCurrencyFrom(context.Background(), "bid", "EUR", 60000, client, []robosatsCoordinator{
		{Alias: "temple", Onion: "http://flaky.test"},
		{Alias: "bazaar", Onion: "http://ok.test"},
	})
	if result == nil || result.status() != fetchStatusComplete {
		t.Fatalf("result = %+v, want complete", result)
	}
	if want := "[flaky.test ok.test flaky.test]"; fmt.Sprint(hosts) != want {
		t.Fatalf("request order = %v, want %s", hosts, want)
	}
	if gap := retriedAt.Sub(failedAt); gap < delay {
		t.Fatalf("retry came %v after the failure, want >= %v", gap, delay)
	}
}

// A run that is cancelled while a retry waits counts the coordinator as failed
// and does not send the retry.
func TestFetchRobosatsRetryStopsWhenContextEnds(t *testing.T) {
	setRetryDelay(t, &robosatsRetryDelay, time.Hour)
	var flakyHits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "flaky.test" {
			flakyHits.Add(1)
			return nil, errors.New("host unreachable")
		}
		return jsonResponse(http.StatusOK, robosatsOneOffer), nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	result := fetchRobosatsCurrencyFrom(ctx, "ask", "EUR", 60000, client, []robosatsCoordinator{
		{Alias: "lake", Onion: "http://flaky.test"},
		{Alias: "bazaar", Onion: "http://ok.test"},
	})
	if result == nil || result.status() != fetchStatusIncomplete {
		t.Fatalf("result = %+v, want incomplete", result)
	}
	if flakyHits.Load() != 1 {
		t.Fatalf("flaky coordinator hits = %d, want 1 (no retry after the context ended)", flakyHits.Load())
	}
}

// --- Peach ---

func TestFetchPeachRetriesServerErrorsOnly(t *testing.T) {
	cases := []struct {
		status    int
		wantCalls int32
		wantOK    bool
	}{
		{521, 2, true}, // Cloudflare: origin down, then back
		{http.StatusServiceUnavailable, 2, true},
		{http.StatusTooManyRequests, 1, false},
		{http.StatusBadRequest, 1, false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return jsonResponse(tc.status, "error code: "+fmt.Sprint(tc.status)), nil
				}
				return jsonResponse(http.StatusOK, `{"offers":[{"id":"p-1","amount":30000,"meansOfPayment":{"EUR":["revolut"]},"prices":{"EUR":17}}],"remaining":0}`), nil
			})}
			result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "ask", "EUR", 60000)
			if calls.Load() != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", calls.Load(), tc.wantCalls)
			}
			if gotOK := result != nil && result.status() == fetchStatusComplete; gotOK != tc.wantOK {
				t.Fatalf("result = %+v, complete = %v, want %v", result, gotOK, tc.wantOK)
			}
		})
	}
}

func TestFetchPeachRetriesTransportErrorAfterDelay(t *testing.T) {
	const delay = 60 * time.Millisecond
	setRetryDelay(t, &peachRetryDelay, delay)
	var mu sync.Mutex
	var times []time.Time
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		times = append(times, time.Now())
		if len(times) == 1 {
			return nil, errors.New("read: connection reset by peer")
		}
		return jsonResponse(http.StatusOK, `{"offers":[],"remaining":0}`), nil
	})}

	result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "bid", "EUR", 60000)
	if result == nil || result.status() != fetchStatusComplete {
		t.Fatalf("result = %+v, want complete after the retry", result)
	}
	if len(times) != 2 || times[1].Sub(times[0]) < delay {
		t.Fatalf("requests at %v, want 2 with a gap >= %v", times, delay)
	}
}

// peachTwoPageBook serves a two-page bid book with EUR and CHF offers and
// counts requests per page. failPage1 makes page 1 answer 503 that many times.
type peachTwoPageBook struct {
	calls     atomic.Int32
	failPage1 atomic.Int32
	hold      chan struct{} // when set, page 0 waits for it to close
}

func (b *peachTwoPageBook) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b.calls.Add(1)
		if req.Method == http.MethodPost {
			if req.URL.Query().Get("page") == "0" {
				return jsonResponse(http.StatusOK, `{"offers":[],"remaining":1}`), nil
			}
			return jsonResponse(http.StatusOK, `{"offers":[],"remaining":0}`), nil
		}
		switch req.URL.Query().Get("page") {
		case "0":
			if b.hold != nil {
				<-b.hold
			}
			return jsonResponse(http.StatusOK, `{"offers":[{"id":21,"type":"bid","amount":30000,"premium":0,"meansOfPayment":{"EUR":["sepa"]},"prices":{"EUR":17}}],"remaining":1}`), nil
		default:
			if b.failPage1.Load() > 0 {
				b.failPage1.Add(-1)
				return jsonResponse(http.StatusServiceUnavailable, "<html>"), nil
			}
			return jsonResponse(http.StatusOK, `{"offers":[{"id":22,"type":"bid","amount":30000,"premium":1,"meansOfPayment":{"CHF":["twint"]},"prices":{"CHF":16}}],"remaining":0}`), nil
		}
	})}
}

// Markets of one direction share a single download of the book per run.
func TestPeachBookCacheDownloadsEachDirectionOnce(t *testing.T) {
	book := &peachTwoPageBook{}
	books := newPeachBookCache()
	client := book.client()

	eur := fetchPeachBitcoinCurrencyWithBooks(context.Background(), books, client, "https://peach.test", "bid", "EUR", 60000)
	chf := fetchPeachBitcoinCurrencyWithBooks(context.Background(), books, client, "https://peach.test", "bid", "CHF", 60000)
	gbp := fetchPeachBitcoinCurrencyWithBooks(context.Background(), books, client, "https://peach.test", "bid", "GBP", 60000)

	if book.calls.Load() != 2 {
		t.Fatalf("requests = %d, want 2 (one download of the two-page book)", book.calls.Load())
	}
	for name, r := range map[string]*fetchResult{"EUR": eur, "CHF": chf, "GBP": gbp} {
		if r == nil || r.status() != fetchStatusComplete {
			t.Fatalf("%s result = %+v, want complete", name, r)
		}
	}
	if len(eur.Offers) != 1 || eur.Offers[0].OfferID != "bid:21" {
		t.Fatalf("EUR offers = %+v, want bid:21", eur.Offers)
	}
	if len(chf.Offers) != 1 || chf.Offers[0].OfferID != "bid:22" {
		t.Fatalf("CHF offers = %+v, want bid:22", chf.Offers)
	}
	if len(gbp.Offers) != 0 {
		t.Fatalf("GBP offers = %+v, want none", gbp.Offers)
	}

	// The other direction is a different book.
	fetchPeachBitcoinCurrencyWithBooks(context.Background(), books, client, "https://peach.test", "ask", "EUR", 60000)
	if book.calls.Load() != 4 {
		t.Fatalf("requests = %d, want 4 after the ask book", book.calls.Load())
	}
}

// An incomplete download is not shared: the next market downloads again.
func TestPeachBookCacheRetriesIncompleteBookForNextMarket(t *testing.T) {
	book := &peachTwoPageBook{}
	book.failPage1.Store(2) // the first download's page 1 and its retry fail
	books := newPeachBookCache()
	client := book.client()

	eur := fetchPeachBitcoinCurrencyWithBooks(context.Background(), books, client, "https://peach.test", "bid", "EUR", 60000)
	if eur == nil || eur.status() != fetchStatusIncomplete || len(eur.Offers) != 1 {
		t.Fatalf("EUR result = %+v, want incomplete with the page-0 offer", eur)
	}
	if book.calls.Load() != 3 {
		t.Fatalf("requests = %d, want 3 (page 0, page 1, its retry)", book.calls.Load())
	}

	chf := fetchPeachBitcoinCurrencyWithBooks(context.Background(), books, client, "https://peach.test", "bid", "CHF", 60000)
	if chf == nil || chf.status() != fetchStatusComplete || len(chf.Offers) != 1 {
		t.Fatalf("CHF result = %+v, want complete after a fresh download", chf)
	}
	fetchPeachBitcoinCurrencyWithBooks(context.Background(), books, client, "https://peach.test", "bid", "GBP", 60000)
	if book.calls.Load() != 5 {
		t.Fatalf("requests = %d, want 5 (the complete book is then shared)", book.calls.Load())
	}
}

// Two workers asking for the same direction at once wait for one download.
func TestPeachBookCacheConcurrentMarketsShareOneDownload(t *testing.T) {
	book := &peachTwoPageBook{hold: make(chan struct{})}
	books := newPeachBookCache()
	client := book.client()

	var wg sync.WaitGroup
	results := make([]*fetchResult, 2)
	for i, currency := range []string{"EUR", "CHF"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = fetchPeachBitcoinCurrencyWithBooks(context.Background(), books, client, "https://peach.test", "bid", currency, 60000)
		}()
	}
	time.Sleep(20 * time.Millisecond) // let both markets reach the cache
	close(book.hold)
	wg.Wait()

	if book.calls.Load() != 2 {
		t.Fatalf("requests = %d, want 2 (one shared download)", book.calls.Load())
	}
	for i, r := range results {
		if r == nil || r.status() != fetchStatusComplete || len(r.Offers) != 1 {
			t.Fatalf("result %d = %+v, want complete with one offer", i, r)
		}
	}
}

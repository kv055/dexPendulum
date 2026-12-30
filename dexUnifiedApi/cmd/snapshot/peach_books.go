package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"commons/offerprice"
)

// peachRetryDelay is the wait before the single retry of a Peach page that
// failed with a server error, a timeout or a dropped connection. On prod these
// were short outages: Cloudflare answered 503 or 521 ("origin down") for about
// a second, and the next requests succeeded.
var peachRetryDelay = 3 * time.Second

// peachBookCache shares one download of each Peach direction book across the
// currency markets of a snapshot run. Peach's search endpoint has no currency
// filter, so each market used to download the whole buy or sell book and keep
// only its own currency: a run fetched the same pages once per currency. The
// snapshot binary runs one pass per process, so the package-level cache lives
// exactly one run.
//
// Only a complete book is shared. When a download ends incomplete even after
// its page retry, the market that ran it gets the partial book and the next
// market of that direction downloads again. A failed download therefore costs
// only the markets that used it, as before the cache.
type peachBookCache struct {
	mu    sync.Mutex
	books map[string]*peachBook
}

type peachBook struct {
	slot     chan struct{} // held while a download of this book runs or is read
	offers   []peachOffer  // read-only once complete
	complete bool
}

var peachBooks = newPeachBookCache()

func newPeachBookCache() *peachBookCache {
	return &peachBookCache{books: map[string]*peachBook{}}
}

// get returns the direction's book and whether it is complete. Markets of the
// same direction wait for a download in progress instead of starting their
// own. A nil cache downloads the book for this call alone.
func (c *peachBookCache) get(ctx context.Context, client *http.Client, baseURL, direction string) ([]peachOffer, bool) {
	if c == nil {
		return sweepPeachBook(ctx, client, baseURL, direction)
	}
	key := strings.TrimRight(baseURL, "/") + "\x00" + direction
	c.mu.Lock()
	book, ok := c.books[key]
	if !ok {
		book = &peachBook{slot: make(chan struct{}, 1)}
		c.books[key] = book
	}
	c.mu.Unlock()

	select {
	case book.slot <- struct{}{}:
	case <-ctx.Done():
		return nil, false
	}
	defer func() { <-book.slot }()
	if book.complete {
		return book.offers, true
	}
	offers, complete := sweepPeachBook(ctx, client, baseURL, direction)
	if complete {
		book.offers, book.complete = offers, true
	}
	return offers, complete
}

type peachSearchResponse struct {
	Offers    []peachOffer `json:"offers"`
	Total     int          `json:"total"`
	Remaining int          `json:"remaining"`
}

// sweepPeachBook pages through one direction's whole book. It is complete only
// when Peach reports no remaining offers; a page that still fails after its
// retry ends the sweep with the offers read so far.
func sweepPeachBook(ctx context.Context, client *http.Client, baseURL, direction string) ([]peachOffer, bool) {
	started := time.Now()
	var all []peachOffer
	complete, failed := false, false
	pages := 0
	for page := 0; page < peachSearchMaxPages; page++ {
		pages++
		pr, err := fetchPeachPageWithRetry(ctx, client, baseURL, direction, page)
		if err != nil {
			failed = true
			break
		}
		all = append(all, pr.Offers...)
		if pr.Remaining <= 0 {
			complete = true
			break
		}
	}
	if !complete && !failed {
		fmt.Printf("[PeachBitcoin] pagination incomplete after %d pages\n", peachSearchMaxPages)
	}
	// Offers that arrive but cannot be read in any currency mean Peach changed
	// the format (e.g. renamed a field), not that the book is empty. Fail, so
	// the run does not confirm every live offer of this side as closed. This
	// looks at the whole book: one odd offer alone on a page is harmless.
	if complete && len(all) > 0 && !slices.ContainsFunc(all, func(o peachOffer) bool { return peachOfferReadable(o, direction) }) {
		slog.ErrorContext(ctx, "peach book unreadable: no offer has the expected fields",
			"exchange", "peachbitcoin", "direction", direction, "offers", len(all))
		all, complete = nil, false
	}
	slog.InfoContext(ctx, "peach book download",
		"exchange", "peachbitcoin",
		"direction", direction,
		"pages", pages,
		"offers", len(all),
		"complete", complete,
		"duration_ms", time.Since(started).Milliseconds())
	return all, complete
}

// peachOfferReadable reports whether the offer maps to a quote in at least one
// of its currencies.
func peachOfferReadable(o peachOffer, direction string) bool {
	for currency := range o.Prices {
		if _, ok := mapPeachOfferCurrency(o, direction, currency); ok {
			return true
		}
	}
	return false
}

// fetchPeachPageWithRetry fetches one page and retries it once, after
// peachRetryDelay, when the failure looks transient.
func fetchPeachPageWithRetry(ctx context.Context, client *http.Client, baseURL, direction string, page int) (peachSearchResponse, error) {
	pr, retryable, err := fetchPeachPage(ctx, client, baseURL, direction, page)
	if err == nil || !retryable || ctx.Err() != nil {
		return pr, err
	}
	slog.WarnContext(ctx, "peach page retry",
		"exchange", "peachbitcoin", "direction", direction, "page", page, "error", err)
	if waitErr := sleepContext(ctx, peachRetryDelay); waitErr != nil {
		return pr, err
	}
	pr, _, err = fetchPeachPage(ctx, client, baseURL, direction, page)
	return pr, err
}

// fetchPeachPage requests one search page. retryable is true for a transport
// error, a failed body read and an HTTP 5xx answer; a 4xx answer or a body
// that does not parse would fail again unchanged.
func fetchPeachPage(ctx context.Context, client *http.Client, baseURL, direction string, page int) (pr peachSearchResponse, retryable bool, err error) {
	base := strings.TrimRight(baseURL, "/")
	var body io.Reader
	var method, reqURL string
	if direction == "bid" {
		// The legacy POST book contains unpriced indications of interest.
		// Peach Web uses this public v069-backed book with explicit bounds.
		method = http.MethodGet
		reqURL = fmt.Sprintf("%s/v1/offer/search/buy?page=%d&size=%d&minPremium=-1000&maxPremium=1000", base, page, peachSearchPageSize)
	} else if direction == "ask" {
		method = http.MethodPost
		reqURL = fmt.Sprintf("%s/v1/offer/search?page=%d&size=%d&sortBy=lowestPremium", base, page, peachSearchPageSize)
		body = strings.NewReader(`{"type":"ask"}`)
	} else {
		return pr, false, fmt.Errorf("unknown Peach direction %q", direction)
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL, body)
	if err != nil {
		fmt.Printf("[PeachBitcoin] Request error: %v\n", err)
		return pr, false, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("[PeachBitcoin] Error: %v\n", err)
		return pr, true, err
	}
	respBody, readErr := readAllLimited(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		fmt.Printf("[PeachBitcoin] Response read error: %v\n", readErr)
		return pr, true, readErr
	}
	if resp.StatusCode != http.StatusOK {
		fmt.Printf("[PeachBitcoin] HTTP %d: %s\n", resp.StatusCode, string(respBody))
		return pr, resp.StatusCode >= http.StatusInternalServerError, fmt.Errorf("peach search: HTTP %d", resp.StatusCode)
	}
	if direction == "bid" {
		pr, retryable, err = decodePeachBidPage(respBody)
		if err != nil {
			fmt.Printf("[PeachBitcoin] Bid parse error: %v\n", err)
		}
		return pr, retryable, err
	}
	if err := json.Unmarshal(respBody, &pr); err != nil {
		fmt.Printf("[PeachBitcoin] Parse error: %v — body: %s\n", err, string(respBody))
		return pr, false, err
	}
	return pr, false, nil
}

// The priced book uses numeric IDs, unlike the string IDs of legacy asks.
// Decode the ID separately and keep the original pagination metadata.
func decodePeachBidPage(body []byte) (peachSearchResponse, bool, error) {
	var page struct {
		Offers []struct {
			peachOffer
			ID     int64  `json:"id"`
			Type   string `json:"type"`
			UserID string `json:"userId"`
		} `json:"offers"`
		Total     int  `json:"total"`
		Remaining *int `json:"remaining"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return peachSearchResponse{}, false, err
	}
	if page.Offers == nil || page.Remaining == nil || *page.Remaining < 0 {
		return peachSearchResponse{}, false, fmt.Errorf("invalid Peach bid page")
	}
	result := peachSearchResponse{Total: page.Total, Remaining: *page.Remaining}
	for _, bid := range page.Offers {
		// Without a valid ID and type the ID stays empty and the mapper skips
		// the offer. It is kept so sweepPeachBook can tell an unreadable book
		// from an empty one.
		o := bid.peachOffer
		if bid.ID > 0 && bid.Type == "bid" {
			o.ID = fmt.Sprintf("%s%d", offerprice.PeachBidPrefix, bid.ID)
		}
		if o.User.ID == "" {
			o.User.ID = bid.UserID
		}
		result.Offers = append(result.Offers, o)
	}
	return result, false, nil
}

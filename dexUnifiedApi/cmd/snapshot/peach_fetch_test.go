package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
)

func TestFetchPeachRejectsNonOKResponse(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(status, `{"error":"temporarily unavailable"}`), nil
			})}

			if result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "ask", "EUR", 60000); result != nil {
				t.Fatalf("result = %#v, want nil for HTTP %d", result, status)
			}
		})
	}
}

func TestFetchPeachRejectsMidPaginationFailure(t *testing.T) {
	page0 := `{"offers":[{"id":"p-1","amount":30000,"meansOfPayment":{"EUR":["revolut"]},"prices":{"EUR":17}}],"remaining":1}`

	t.Run("transport error", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("page") == "0" {
				return jsonResponse(http.StatusOK, page0), nil
			}
			return nil, errors.New("upstream reset")
		})}
		if result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "ask", "EUR", 60000); result == nil || result.status() != fetchStatusIncomplete {
			t.Fatalf("result = %#v, want incomplete after page-1 transport error", result)
		} else if len(result.Offers) != 1 || result.Offers[0].OfferID != "p-1" {
			t.Fatalf("offers = %#v, want page-0 offer kept", result.Offers)
		}
	})

	t.Run("parse error", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("page") == "0" {
				return jsonResponse(http.StatusOK, page0), nil
			}
			return jsonResponse(http.StatusOK, `{not-json`), nil
		})}
		if result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "ask", "EUR", 60000); result == nil || result.status() != fetchStatusIncomplete {
			t.Fatalf("result = %#v, want incomplete after page-1 parse error", result)
		} else if len(result.Offers) != 1 || result.Offers[0].OfferID != "p-1" {
			t.Fatalf("offers = %#v, want page-0 offer kept", result.Offers)
		}
	})
}

func TestFetchPeachRejectsResponseReadFailure(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(failingReader{}),
		}, nil
	})}

	if result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "ask", "EUR", 60000); result != nil {
		t.Fatalf("result = %#v, want nil after body read failure", result)
	}
}

func TestFetchPeachAcceptsConfirmedEmptyBook(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"offers":[],"remaining":0}`), nil
	})}

	result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "bid", "GBP", 50000)
	if result == nil {
		t.Fatal("result = nil, want successful empty book")
	}
	if len(result.Offers) != 0 {
		t.Fatalf("offers = %d, want 0", len(result.Offers))
	}
	if result.status() != fetchStatusComplete {
		t.Fatalf("status = %q, want complete", result.status())
	}
}

func TestFetchPeachMapsOfferFromSecondPage(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Query().Get("page") {
		case "0":
			return jsonResponse(http.StatusOK, `{"offers":[],"remaining":1}`), nil
		case "1":
			return jsonResponse(http.StatusOK, `{"offers":[{"id":"p-2","amount":30000,"meansOfPayment":{"EUR":["revolut"]},"prices":{"EUR":17}}],"remaining":0}`), nil
		default:
			t.Fatalf("unexpected page: %s", req.URL.RawQuery)
			return nil, errors.New("unexpected page")
		}
	})}

	result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test/", "ask", "EUR", 60000)
	if result == nil || len(result.Offers) != 1 {
		t.Fatalf("result = %#v, want one offer from page 1", result)
	}
	if result.Offers[0].OfferID != "p-2" {
		t.Fatalf("offer id = %q, want p-2", result.Offers[0].OfferID)
	}
}

func TestFetchPeachCurrencyMissIsEmptyBook(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"offers":[{"id":"p-eur","amount":30000,"meansOfPayment":{"EUR":["revolut"]},"prices":{"EUR":17}}],"remaining":0}`), nil
	})}

	result := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "ask", "CHF", 60000)
	if result == nil {
		t.Fatal("result = nil, want successful empty book for currency miss")
	}
	if len(result.Offers) != 0 {
		t.Fatalf("offers = %d, want 0 after CHF filter on EUR-only book", len(result.Offers))
	}
	if result.status() != fetchStatusComplete {
		t.Fatalf("status = %q, want complete empty currency miss", result.status())
	}
}

func TestFetchPeachBidRequiresQuotedCurrencyAndPremium(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/v1/offer/search/buy" || q.Get("minPremium") != "-1000" || q.Get("maxPremium") != "1000" || q.Get("page") != "0" || q.Get("size") == "" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		return jsonResponse(http.StatusOK, `{"offers":[
			{"id":123,"type":"bid","user":{"id":"maker"},"amount":100000,"premium":0,"meansOfPayment":{"EUR":["sepa"]},"prices":{"EUR":47.02}},
			{"id":128,"type":"bid","userId":"maker-fallback","amount":100000,"premium":2,"meansOfPayment":{"EUR":["sepa"]},"prices":{"EUR":48.00}},
			{"id":124,"type":"bid","amount":100000,"premium":1,"meansOfPayment":{"EUR":["sepa"]},"prices":{"CHF":46}},
			{"id":125,"type":"bid","amount":100000,"meansOfPayment":{"EUR":["sepa"]},"prices":{"EUR":49}},
			{"id":126,"type":"bid","amount":100000,"premium":1,"meansOfPayment":{"EUR":["sepa"]},"prices":{"EUR":0}},
			{"id":127,"type":"bid","amount":100000,"meansOfPayment":{"EUR":["sepa"]}}
		],"remaining":0}`), nil
	})}
	got := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "bid", "EUR", 50000)
	if got == nil || len(got.Offers) != 2 {
		t.Fatalf("got %+v", got)
	}
	o := got.Offers[0]
	if o.OfferID != "bid:123" || o.MakerID != "maker" || o.Price != 47020 || *o.FiatMaxExact != 47.02 || *o.BTCMax != 0.001 {
		t.Fatalf("bad bid %+v", o)
	}
	o2 := got.Offers[1]
	if o2.OfferID != "bid:128" || o2.MakerID != "maker-fallback" || o2.Price != 48000 {
		t.Fatalf("bad fallback bid %+v", o2)
	}
}

func TestPeachBidInvalidBookIsNotConfirmedEmpty(t *testing.T) {
	for _, raw := range []string{`{}`, `{"offers":[]}`, `{"remaining":0}`} {
		if _, _, err := decodePeachBidPage([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

// Every field a quote needs can be renamed by Peach, on either side. Offers
// that arrive but cannot be read must not be reported as an empty book.
func TestPeachBookWithUnreadableOffersIsFailed(t *testing.T) {
	for name, tc := range map[string]struct{ direction, offer string }{
		"bid premium renamed": {"bid", `{"id":1,"type":"bid","amount":100000,"prices":{"EUR":47},"meansOfPayment":{"EUR":["sepa"]}}`},
		"bid prices renamed":  {"bid", `{"id":1,"type":"bid","amount":100000,"premium":1,"meansOfPayment":{"EUR":["sepa"]}}`},
		"bid type renamed":    {"bid", `{"id":1,"amount":100000,"premium":1,"prices":{"EUR":47},"meansOfPayment":{"EUR":["sepa"]}}`},
		"bid id renamed":      {"bid", `{"type":"bid","amount":100000,"premium":1,"prices":{"EUR":47},"meansOfPayment":{"EUR":["sepa"]}}`},
		"bid amount renamed":  {"bid", `{"id":1,"type":"bid","premium":1,"prices":{"EUR":47},"meansOfPayment":{"EUR":["sepa"]}}`},
		"bid methods renamed": {"bid", `{"id":1,"type":"bid","amount":100000,"premium":1,"prices":{"EUR":47}}`},
		"ask prices renamed":  {"ask", `{"id":"1","type":"ask","amount":100000,"premium":1,"meansOfPayment":{"EUR":["sepa"]}}`},
		"ask methods renamed": {"ask", `{"id":"1","type":"ask","amount":100000,"premium":1,"prices":{"EUR":47}}`},
	} {
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"offers":[`+tc.offer+`],"total":1,"remaining":0}`), nil
		})}
		if got := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", tc.direction, "EUR", 50000); got != nil {
			t.Errorf("%s: status = %q with %d offers, want a failed fetch", name, got.status(), len(got.Offers))
		}
	}
}

// One odd bid that happens to be alone on the last page must not mark the
// whole book incomplete: closed bids would then stay live on every run.
func TestPeachBookToleratesUnusableLastPage(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("page") == "0" {
			return jsonResponse(http.StatusOK, `{"offers":[{"id":1,"type":"bid","amount":100000,"premium":1,"prices":{"EUR":47},"meansOfPayment":{"EUR":["sepa"]}}],"total":2,"remaining":1}`), nil
		}
		return jsonResponse(http.StatusOK, `{"offers":[{"id":2,"type":"bid","amount":100000,"prices":{"EUR":47},"meansOfPayment":{"EUR":["sepa"]}}],"total":2,"remaining":0}`), nil
	})}
	got := fetchPeachBitcoinCurrencyFrom(context.Background(), client, "https://peach.test", "bid", "EUR", 50000)
	if got == nil || got.status() != fetchStatusComplete || len(got.Offers) != 1 {
		t.Fatalf("got %+v, want a complete book with one bid", got)
	}
}

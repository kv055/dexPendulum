package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dexTakerController/internal/db"
	"dexTakerController/internal/healthcheck"
	"dexTakerController/internal/tradeflow"
)

type fakeParkedTrades struct {
	tx              *db.Transaction
	resumed, closed int
	resumeTo        db.TransactionStatus
	err             error
	operator, note  string
}

func (f *fakeParkedTrades) GetTransaction(id uint) (*db.Transaction, error) {
	if f.tx.ID != id {
		return nil, fmt.Errorf("transaction not found with ID %d", id)
	}
	cp := *f.tx
	return &cp, nil
}

func (f *fakeParkedTrades) ResumeRelease(_ context.Context, tx *db.Transaction, operator, note string) (*db.Transaction, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.resumed++
	f.operator, f.note = operator, note
	tx.Status = f.resumeTo
	return tx, nil
}

func (f *fakeParkedTrades) CloseParkedTrade(_ context.Context, tx *db.Transaction, operator, note string) (*db.Transaction, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.closed++
	f.operator, f.note = operator, note
	tx.TransactionComplete = true
	return tx, nil
}

type fakeHedgeVerifier struct {
	err   error
	calls int
}

func (f *fakeHedgeVerifier) VerifyHedgeFlat(context.Context, *db.Transaction) error {
	f.calls++
	return f.err
}

func resolveReview(t *testing.T, s *Server, id, operator, body string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	req := httptest.NewRequest(http.MethodPost, "/api/transactions/"+id+"/resolve-review", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Secret", "s3cret")
	if operator != "" {
		req.Header.Set(OperatorHeader, operator)
	}
	w := httptest.NewRecorder()
	s.internalSecretMiddleware(mux).ServeHTTP(w, req)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("response %d %q: %v", w.Code, w.Body.String(), err)
	}
	return w.Code, out
}

func parkedServer(status db.TransactionStatus) (*Server, *fakeParkedTrades, *fakeHedgeVerifier, *countingEnqueuer) {
	store := &fakeParkedTrades{tx: &db.Transaction{ID: 7, Status: status}, resumeTo: db.StatusDexFiatHasArrived}
	hedge, queue := &fakeHedgeVerifier{}, &countingEnqueuer{}
	return NewServer(":0", nil).WithDexRelease(queue, "").WithParkedTrades(store, hedge).WithInternalSecret("s3cret"), store, hedge, queue
}

func TestResumeParkedRelease(t *testing.T) {
	s, store, hedge, queue := parkedServer(db.StatusTransactionNeedsReview)
	code, out := resolveReview(t, s, "7", "kili", `{"action":"resume_release","confirmed":true}`)
	if code != 200 || store.resumed != 1 || store.operator != "kili" || hedge.calls != 0 || len(queue.enqueued) != 1 || out["release_enqueued"] != true || out["status"] != "DexFiatHasArrived" {
		t.Fatalf("%d %v %+v", code, out, store)
	}
	store.resumeTo = db.StatusDexPositionTaken
	code, out = resolveReview(t, s, "7", "kili", `{"action":"resume_release","confirmed":true}`)
	if code != 200 || len(queue.enqueued) != 1 || out["release_enqueued"] != false {
		t.Fatalf("release queued without valid fiat evidence: %d %v", code, out)
	}
}

func TestCloseParkedTradeRequiresFlatHedge(t *testing.T) {
	s, store, hedge, queue := parkedServer(db.StatusHedgeFailedNeedsReview)
	body := `{"action":"close","confirmed":true,"note":"sold the BTC on Kraken"}`
	hedge.err = fmt.Errorf("%w: binance_futures still shows a short position of 0.01000000 BTC", healthcheck.ErrHedgeNotFlat)
	if code, out := resolveReview(t, s, "7", "kili", body); code != 409 || out["code"] != "hedge_open" || store.closed != 0 {
		t.Fatalf("closed with an open hedge: %d %v", code, out)
	}
	hedge.err = nil
	code, out := resolveReview(t, s, "7", "kili", body)
	if code != 200 || store.closed != 1 || store.note != "sold the BTC on Kraken" || out["transaction_complete"] != true || len(queue.enqueued) != 0 {
		t.Fatalf("%d %v", code, out)
	}
}

type fakeRefillRetrier struct {
	fakeTradeFlowRunner
	calls          int
	err            error
	operator, note string
}

func (f *fakeRefillRetrier) RetryPoolRefill(_ context.Context, id uint, operator, note string) (*db.Transaction, error) {
	f.calls++
	f.operator, f.note = operator, note
	return &db.Transaction{ID: id, Status: db.StatusDexPositionTaken}, f.err
}

func TestRetryParkedRefill(t *testing.T) {
	s, store, hedge, queue := parkedServer(db.StatusDexPositionTaken)
	body := `{"action":"retry_refill","confirmed":true,"note":"nothing in the order history"}`
	if code, _ := resolveReview(t, s, "7", "kili", body); code != 503 {
		t.Fatalf("no refill worker: %d", code)
	}
	refill := &fakeRefillRetrier{}
	s.WithTradeFlow(refill)
	code, out := resolveReview(t, s, "7", "kili", body)
	if code != 200 || refill.calls != 1 || refill.operator != "kili" || refill.note != "nothing in the order history" ||
		out["action"] != "retry_refill" || out["release_enqueued"] != false || !strings.Contains(fmt.Sprint(out["message"]), "refill worker") {
		t.Fatalf("%d %v %+v", code, out, refill)
	}
	if code, out := resolveReview(t, s, "7", "kili", `{"action":"retry_refill"}`); code != 400 || out["code"] != "not_confirmed" || refill.calls != 1 {
		t.Fatalf("unconfirmed: %d %v", code, out)
	}
	refill.err = fmt.Errorf("%w: the BTC was already bought", tradeflow.ErrRefillNotRetryable)
	if code, out := resolveReview(t, s, "7", "kili", body); code != 409 || out["code"] != "refill_not_retryable" || !strings.Contains(fmt.Sprint(out), "already bought") {
		t.Fatalf("refusal: %d %v", code, out)
	}
	if store.closed+store.resumed+hedge.calls+len(queue.enqueued) != 0 {
		t.Fatal("a refill retry touched the DEX trade")
	}
}

func TestResolveReviewRejectsBadRequests(t *testing.T) {
	s, store, _, _ := parkedServer(db.StatusTransactionNeedsReview)
	for name, tc := range map[string]struct {
		id, operator, body, code string
		status                   int
	}{
		"no operator":    {"7", "unknown", `{"action":"close","confirmed":true,"note":"x"}`, "operator_missing", 400},
		"unknown action": {"7", "kili", `{"action":"release","confirmed":true}`, "invalid_request", 400},
		"not confirmed":  {"7", "kili", `{"action":"close","note":"x"}`, "not_confirmed", 400},
		"no note":        {"7", "kili", `{"action":"close","confirmed":true,"note":" "}`, "note_required", 400},
		"unknown trade":  {"8", "kili", `{"action":"close","confirmed":true,"note":"x"}`, "not_found", 404},
	} {
		if status, out := resolveReview(t, s, tc.id, tc.operator, tc.body); status != tc.status || out["code"] != tc.code {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	for err, code := range map[error]string{
		db.ErrNotResumable:                          "not_resumable",
		fmt.Errorf("%w: x", db.ErrTradeStillActive): "still_active",
		db.ErrExecutionBusy:                         "busy",
		fmt.Errorf("%w: 7", db.ErrStaleTransaction): "changed",
	} {
		store.err = err
		if status, out := resolveReview(t, s, "7", "kili", `{"action":"resume_release","confirmed":true}`); status != 409 || out["code"] != code {
			t.Errorf("%v: %d %v", err, status, out)
		}
	}
	store.err = errors.New("database down")
	if status, _ := resolveReview(t, s, "7", "kili", `{"action":"resume_release","confirmed":true}`); status != 503 {
		t.Errorf("storage failure returned %d", status)
	}
	if store.closed+store.resumed != 0 {
		t.Fatal("a rejected request changed the trade")
	}

	running, store, _, _ := parkedServer(db.StatusDexPositionTaken)
	if status, out := resolveReview(t, running, "7", "kili", `{"action":"close","confirmed":true,"note":"x"}`); status != 409 || out["code"] != "not_parked" || store.closed != 0 {
		t.Fatalf("closed a running trade: %d %v", status, out)
	}
	if status, _ := resolveReview(t, NewServer(":0", nil).WithInternalSecret("s3cret"), "7", "kili", `{"action":"close","confirmed":true,"note":"x"}`); status != 503 {
		t.Fatalf("unwired endpoint returned %d", status)
	}
}

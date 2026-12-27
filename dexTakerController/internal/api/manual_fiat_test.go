package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"dexTakerController/internal/db"
)

// fakeManualFiat mimics the conditional UPDATE: only the first confirmation of
// a DexPositionTaken bid advances it.
type fakeManualFiat struct {
	mu       sync.Mutex
	txs      map[uint]*db.Transaction
	evidence map[uint]db.ManualFiatEvidence
}

func (f *fakeManualFiat) ConfirmFiatReceivedManually(_ context.Context, id uint, ev db.ManualFiatEvidence) (*db.Transaction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tx, ok := f.txs[id]
	if !ok {
		return nil, db.ErrManualFiatNotFound
	}
	switch {
	case tx.Status == db.StatusDexPositionTaken && !tx.TransactionComplete:
		tx.Status = db.StatusDexFiatHasArrived
		if f.evidence == nil {
			f.evidence = map[uint]db.ManualFiatEvidence{}
		}
		f.evidence[id] = ev
		snapshot := *tx
		return &snapshot, nil
	case tx.Status == db.StatusDexFiatHasArrived || tx.Status == db.StatusDexPositionReleased:
		snapshot := *tx
		return &snapshot, db.ErrManualFiatAlreadyConfirmed
	default:
		snapshot := *tx
		return &snapshot, db.ErrManualFiatWrongStatus
	}
}

type countingEnqueuer struct {
	mu       sync.Mutex
	enqueued []uint
	full     bool
}

func (c *countingEnqueuer) Enqueue(id uint) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.full {
		return false
	}
	c.enqueued = append(c.enqueued, id)
	return true
}

func newManualFiatServer(txs ...*db.Transaction) (*Server, *fakeManualFiat, *countingEnqueuer) {
	store := &fakeManualFiat{txs: map[uint]*db.Transaction{}}
	for _, tx := range txs {
		store.txs[tx.ID] = tx
	}
	enq := &countingEnqueuer{}
	s := NewServer(":0", nil).WithDexRelease(enq, "").WithManualFiatConfirmation(store).WithInternalSecret("s3cret")
	return s, store, enq
}

func confirmRequest(s *Server, id, operator, body string, withSecret bool) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	s.registerLegacyRoutes(mux)
	handler := s.internalSecretMiddleware(mux)
	req := httptest.NewRequest(http.MethodPost, "/api/transactions/"+id+"/confirm-fiat-received", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if operator != "" {
		req.Header.Set(OperatorHeader, operator)
	}
	if withSecret {
		req.Header.Set("X-Internal-Secret", "s3cret")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body.Code
}

func TestConfirmFiatReceivedHappyPathEnqueuesRelease(t *testing.T) {
	s, store, enq := newManualFiatServer(&db.Transaction{ID: 7, Direction: "bid", Status: db.StatusDexPositionTaken})
	rec := confirmRequest(s, "7", "kili", `{"note":"seen in Revolut app"}`, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s, want 202", rec.Code, rec.Body.String())
	}
	var resp manualFiatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.ReleaseQueued || resp.TransactionID != 7 || resp.Operator != "kili" || resp.Status != "accepted" {
		t.Fatalf("response = %+v", resp)
	}
	if len(enq.enqueued) != 1 || enq.enqueued[0] != 7 {
		t.Fatalf("enqueued = %v, want [7]", enq.enqueued)
	}
	ev := store.evidence[7]
	if ev.Operator != "kili" || ev.Note != "seen in Revolut app" || ev.Timestamp.IsZero() {
		t.Fatalf("evidence = %+v", ev)
	}
	if store.txs[7].Status != db.StatusDexFiatHasArrived {
		t.Fatalf("status = %s, want DexFiatHasArrived", store.txs[7].Status)
	}
}

func TestConfirmFiatReceivedRejectsWrongStatus(t *testing.T) {
	s, _, enq := newManualFiatServer(&db.Transaction{ID: 8, Direction: "bid", Status: db.StatusCexTradeSuccessful})
	rec := confirmRequest(s, "8", "kili", "", true)
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "invalid_status" {
		t.Fatalf("status = %d body=%s, want 409 invalid_status", rec.Code, rec.Body.String())
	}
	if len(enq.enqueued) != 0 {
		t.Fatalf("enqueued = %v, want none", enq.enqueued)
	}
}

func TestConfirmFiatReceivedRejectsAlreadyConfirmed(t *testing.T) {
	s, _, enq := newManualFiatServer(&db.Transaction{ID: 9, Direction: "bid", Status: db.StatusDexFiatHasArrived})
	rec := confirmRequest(s, "9", "kili", "", true)
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "already_confirmed" {
		t.Fatalf("status = %d body=%s, want 409 already_confirmed", rec.Code, rec.Body.String())
	}
	if len(enq.enqueued) != 0 {
		t.Fatalf("enqueued = %v, want none", enq.enqueued)
	}
}

func TestConfirmFiatReceivedIsIdempotentUnderConcurrency(t *testing.T) {
	s, _, enq := newManualFiatServer(&db.Transaction{ID: 10, Direction: "bid", Status: db.StatusDexPositionTaken})
	var wg sync.WaitGroup
	codes := make(chan int, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- confirmRequest(s, "10", "kili", "", true).Code
		}()
	}
	wg.Wait()
	close(codes)
	accepted := 0
	for code := range codes {
		switch code {
		case http.StatusAccepted:
			accepted++
		case http.StatusConflict:
		default:
			t.Fatalf("unexpected status %d", code)
		}
	}
	if accepted != 1 || len(enq.enqueued) != 1 {
		t.Fatalf("accepted=%d enqueued=%v, want exactly one", accepted, enq.enqueued)
	}
}

func TestConfirmFiatReceivedRejectsUnauthenticated(t *testing.T) {
	s, _, enq := newManualFiatServer(&db.Transaction{ID: 11, Direction: "bid", Status: db.StatusDexPositionTaken})
	if rec := confirmRequest(s, "11", "kili", "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no internal secret: status = %d, want 401", rec.Code)
	}
	if rec := confirmRequest(s, "11", "unknown", "", true); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "operator_missing" {
		t.Fatalf("dashboard fallback accepted: status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := confirmRequest(s, "11", "", "", true); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "operator_missing" {
		t.Fatalf("no operator: status = %d body=%s, want 400 operator_missing", rec.Code, rec.Body.String())
	}
	if len(enq.enqueued) != 0 {
		t.Fatalf("enqueued = %v, want none", enq.enqueued)
	}
}

func TestConfirmFiatReceivedNotFoundAndBadInput(t *testing.T) {
	s, _, _ := newManualFiatServer()
	if rec := confirmRequest(s, "404", "kili", "", true); rec.Code != http.StatusNotFound {
		t.Fatalf("missing tx: status = %d, want 404", rec.Code)
	}
	if rec := confirmRequest(s, "abc", "kili", "", true); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id: status = %d, want 400", rec.Code)
	}
	long := `{"note":"` + strings.Repeat("x", maxManualFiatNoteLen+1) + `"}`
	if rec := confirmRequest(s, "1", "kili", long, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("long note: status = %d, want 400", rec.Code)
	}
}

func TestConfirmFiatReceivedReportsFullQueue(t *testing.T) {
	s, _, enq := newManualFiatServer(&db.Transaction{ID: 12, Direction: "bid", Status: db.StatusDexPositionTaken})
	enq.full = true
	rec := confirmRequest(s, "12", "kili", "", true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	var resp manualFiatResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.ReleaseQueued || !strings.Contains(resp.Message, "queue is full") {
		t.Fatalf("response = %+v, want release_enqueued=false with explanation", resp)
	}
}

func TestConfirmFiatReceivedUnavailableWithoutReleaseWorker(t *testing.T) {
	s := NewServer(":0", nil).WithManualFiatConfirmation(&fakeManualFiat{})
	rec := confirmRequest(s, "1", "kili", "", false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

type fakePreTradeSettings struct {
	settings db.PreTradeSettings
	err      error
}

func (f *fakePreTradeSettings) Get(context.Context) (db.PreTradeSettings, error) {
	return f.settings, f.err
}

func (f *fakePreTradeSettings) SetRequirePaymentNotifications(_ context.Context, v bool) (db.PreTradeSettings, error) {
	if f.err != nil {
		return db.PreTradeSettings{}, f.err
	}
	f.settings.RequirePaymentNotifications = v
	return f.settings, nil
}

func TestPreTradeSettingsGetAndPut(t *testing.T) {
	repo := &fakePreTradeSettings{settings: db.PreTradeSettings{RequirePaymentNotifications: true}}
	s := NewServer(":0", nil).WithPreTradeSettings(repo)
	mux := http.NewServeMux()
	s.registerLegacyRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pre-trade-settings", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"require_payment_notifications":true`) {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/pre-trade-settings", strings.NewReader(`{"require_payment_notifications":false}`)))
	if rec.Code != http.StatusOK || repo.settings.RequirePaymentNotifications {
		t.Fatalf("PUT = %d %s, stored=%v", rec.Code, rec.Body.String(), repo.settings.RequirePaymentNotifications)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/pre-trade-settings", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT without field = %d, want 400", rec.Code)
	}

	repo.err = errors.New("db down")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pre-trade-settings", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET with db error = %d, want 500", rec.Code)
	}
}

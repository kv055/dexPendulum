package healthcheck

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
	"dexTakerController/internal/tradeflow"
)

func TestVerifyHedgeFlat(t *testing.T) {
	flat := &cexaccount.HedgeSnapshot{Side: "flat"}
	short := &cexaccount.HedgeSnapshot{Side: "short", SizeBTC: 0.01}
	placed := func(t *testing.T, age time.Duration) *db.Transaction {
		order, err := json.Marshal(tradeflow.Order{HedgeVenue: "binance_futures", HedgeInstrument: "BTCUSDC"})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := db.MarshalDexOfferCreation(db.DexOfferMeta{TradeflowOrder: order, HedgeAttempts: []db.HedgeAttemptMeta{{Attempt: 1, ClientOrderID: "tf-42-h1", At: time.Now().Add(-age).UTC().Format(time.RFC3339Nano)}}})
		if err != nil {
			t.Fatal(err)
		}
		return &db.Transaction{ID: 42, Status: db.StatusCexTradeflowNeedsReview, DexOfferCreation: raw}
	}
	unconfirmed := func(t *testing.T) *db.Transaction { return placed(t, time.Hour) }
	justPlaced := func(t *testing.T) *db.Transaction { return placed(t, time.Minute) }
	recorded := func(t *testing.T) *db.Transaction { return hedgeReleaseTx(t, db.DexHodlHodl, nil) }
	working := map[string]*cexaccount.HedgeOrderStatus{"tf-42-h1": {ClientOrderID: "tf-42-h1", Status: "open"}}
	canceled := map[string]*cexaccount.HedgeOrderStatus{"tf-42-h1": {ClientOrderID: "tf-42-h1", Status: "canceled"}}

	for name, tc := range map[string]struct {
		tx    func(*testing.T) *db.Transaction
		venue *fakeHedgeCloser
		ok    bool
	}{
		"never hedged":                    {func(*testing.T) *db.Transaction { return &db.Transaction{ID: 1} }, &fakeHedgeCloser{liveErr: errors.New("must not be read")}, true},
		"recorded hedge flat":             {recorded, &fakeHedgeCloser{live: flat}, true},
		"recorded hedge open":             {recorded, &fakeHedgeCloser{live: short}, false},
		"venue unreachable":               {recorded, &fakeHedgeCloser{liveErr: errors.New("timeout")}, false},
		"empty snapshot":                  {recorded, &fakeHedgeCloser{}, false},
		"unconfirmed placement flat":      {unconfirmed, &fakeHedgeCloser{live: flat}, true},
		"unconfirmed placement open":      {unconfirmed, &fakeHedgeCloser{live: short}, false},
		"recent placement unreadable":     {justPlaced, &fakeHedgeCloser{live: flat}, false},
		"recent placement canceled":       {justPlaced, &fakeHedgeCloser{live: flat, orders: canceled}, true},
		"flat but an order still working": {unconfirmed, &fakeHedgeCloser{live: flat, orders: working}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := &HealthChecker{hedge: tc.venue}
			err := h.VerifyHedgeFlat(context.Background(), tc.tx(t))
			if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrHedgeNotFlat)) || len(tc.venue.closes) != 0 {
				t.Fatalf("err=%v, orders placed=%d", err, len(tc.venue.closes))
			}
		})
	}
	if err := (&HealthChecker{}).VerifyHedgeFlat(context.Background(), recorded(t)); !errors.Is(err, ErrHedgeNotFlat) {
		t.Fatalf("missing hedge connection accepted: %v", err)
	}
}

func TestVerifyHedgeFlatReadsReplacementHedge(t *testing.T) {
	tx := hedgeReleaseTx(t, db.DexHodlHodl, nil)
	h := &HealthChecker{hedge: &fakeHedgeCloser{live: &cexaccount.HedgeSnapshot{Side: "flat"}}}
	leg, err := hedgeOpenLegOf(tx)
	if err != nil {
		t.Fatal(err)
	}
	h.recordCloseProof(tx, leg, 0.01, "order_fills", &cexaccount.HedgeSnapshot{Side: "flat"})
	h.hedge = &fakeHedgeCloser{live: &cexaccount.HedgeSnapshot{Side: "short", SizeBTC: 0.01}}
	if err := h.VerifyHedgeFlat(context.Background(), tx); err != nil {
		t.Fatalf("closed hedge rejected: %v", err)
	}
	meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
	meta.RefundHedge = &db.RefundHedge{SizeBTC: 0.01, Attempts: []db.HedgeAttemptMeta{{ClientOrderID: "tf-42-r1"}}}
	tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
	if err := h.VerifyHedgeFlat(context.Background(), tx); !errors.Is(err, ErrHedgeNotFlat) {
		t.Fatalf("open replacement hedge accepted: %v", err)
	}
}

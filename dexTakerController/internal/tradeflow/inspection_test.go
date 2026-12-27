package tradeflow

import (
	"encoding/json"
	"strings"
	"testing"

	"dexTakerController/internal/cexaccount"
)

func TestInspectRecoveryReadOnlyAndBound(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		svc := &queryableSpotService{fakeService: happyFake()}
		store := newFakeStore()
		order := persistOrder()
		if pinned {
			order.SpotBinding = &cexaccount.SpotBinding{Provider: "Binance", SpotKey: "spot", WithdrawalKey: "withdraw"}
		}
		id, err := createTradeflowRow(store, order, "bc1qlnd", "onchain_hub")
		if err != nil {
			t.Fatal(err)
		}
		tx := store.rows[id]
		before, err := json.Marshal(tx)
		if err != nil {
			t.Fatal(err)
		}
		report := strings.Join(New(svc, store).InspectRecovery(t.Context(), tx), " ")
		if pinned {
			if svc.queryCalls != 1 || svc.lastQueryCID != spotClientOrderID(id) || !strings.Contains(report, "could not be verified") {
				t.Fatalf("unexpected lookup for admitted trade: %q", report)
			}
		} else if svc.queryCalls != 0 || !strings.Contains(report, "No pinned spot account") {
			t.Fatalf("queried unbound account: %q", report)
		}
		after, err := json.Marshal(store.rows[id])
		if err != nil || string(before) != string(after) || svc.spotCallCount+svc.hedgeCallCount+svc.withdrawCallCount != 0 {
			t.Fatal("inspection must not alter receipts or make financial submissions")
		}
	}
}

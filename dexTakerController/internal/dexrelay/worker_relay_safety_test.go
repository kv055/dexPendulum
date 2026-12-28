package dexrelay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"dexTakerController/internal/db"
)

// scriptStore fails configured UpdateTransaction calls by sequence number and
// snapshots every successful save so tests can rebuild the row as the DB holds
// it after a crash between two persists.
type scriptStore struct {
	fakeStore
	calls int
	fail  map[int]error
	saved []db.Transaction
}

func (s *scriptStore) UpdateTransaction(tx *db.Transaction) error {
	s.calls++
	if err, ok := s.fail[s.calls]; ok {
		return err
	}
	cp := *tx
	cp.DexOfferCreation = append(json.RawMessage(nil), tx.DexOfferCreation...)
	cp.CexToDexWithdrawalTxDetails = append(json.RawMessage(nil), tx.CexToDexWithdrawalTxDetails...)
	s.saved = append(s.saved, cp)
	return nil
}

// reconcileLND is a fakeLND with scripted LND-history answers.
type reconcileLND struct {
	*fakeLND
	findTxid  string
	findFound bool
	findErr   error
	payStatus string
	payFound  bool
	payErr    error
}

func (r *reconcileLND) FindLabeledSend(context.Context, string, int64, string) (string, bool, error) {
	return r.findTxid, r.findFound, r.findErr
}

func (r *reconcileLND) LookupLightningPayment(context.Context, string) (string, bool, error) {
	return r.payStatus, r.payFound, r.payErr
}

// reportingTaker fails the Bisq2 BTC-sent notification after funds moved.
type reportingTaker struct {
	fakeTaker
	reportErr error
}

func (r reportingTaker) ReportBtcSent(context.Context, string, string, string) error {
	return r.reportErr
}

// resumeRow rebuilds the transaction as the DB holds it: the last successful
// save, still awaiting relay.
func resumeRow(t *testing.T, store *scriptStore, orig *db.Transaction) *db.Transaction {
	t.Helper()
	if len(store.saved) == 0 {
		t.Fatal("no successful save to resume from")
	}
	last := store.saved[len(store.saved)-1]
	return &db.Transaction{
		ID:               orig.ID,
		Status:           db.StatusCexCryptoWithdrawalArrived,
		Dex:              orig.Dex,
		CexBitcoinAmount: orig.CexBitcoinAmount,
		DexOfferID:       last.DexOfferID,
		DexOfferCreation: last.DexOfferCreation,
	}
}

func relayOutcome(t *testing.T, tx *db.Transaction) db.CexToDexRelayDetails {
	t.Helper()
	var relay db.CexToDexRelayDetails
	if err := json.Unmarshal(tx.CexToDexWithdrawalTxDetails, &relay); err != nil {
		t.Fatalf("unmarshal relay details: %v", err)
	}
	return relay
}

// A DB outage on the intent persist must block the broadcast: no durable
// intent, no send.
func TestRelayIntentPersistFailureBlocksBroadcast(t *testing.T) {
	cases := []struct {
		name     string
		exchange string
		taker    fakeTaker
	}{
		{"onchain", "hodlhodl", fakeTaker{deposit: "bc1qdeposit"}},
		{"lightning", "robosats", fakeTaker{invoice: "lnbc1test"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lndClient := &fakeLND{}
			intentWrite := 2
			if c.exchange == "hodlhodl" {
				intentWrite++
			}
			store := &scriptStore{fail: map[int]error{intentWrite: errors.New("db outage")}}
			w := &Worker{repo: store, taker: c.taker, lnd: lndClient, satPerVb: 2, liquidity: fakeLiquidity{}}
			tx := &db.Transaction{
				ID: 1, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexBisq,
				CexBitcoinAmount: 0.01, DexOfferCreation: metaFor(c.exchange),
			}
			err := w.relayToDEX(context.Background(), tx)
			if err == nil || !strings.Contains(err.Error(), "persist relay intent") {
				t.Fatalf("err = %v, want persist relay intent failure", err)
			}
			if lndClient.sendCalls+lndClient.payCalls != 0 {
				t.Fatalf("broadcast without durable intent: send=%d pay=%d", lndClient.sendCalls, lndClient.payCalls)
			}
			if tx.Status != db.StatusCexCryptoWithdrawalArrived {
				t.Fatalf("status = %s, want still %s", tx.Status, db.StatusCexCryptoWithdrawalArrived)
			}
		})
	}
}

// A DB outage spanning the finish persist and the park must not double-send:
// the resume reconciles the recorded intent instead of broadcasting.
func TestRelayNeverResendsAfterFinishPersistFailure(t *testing.T) {
	dbErr := errors.New("db outage")
	lndClient := &fakeLND{}
	store := &scriptStore{fail: map[int]error{4: dbErr, 5: dbErr}}
	w := &Worker{repo: store, taker: fakeTaker{deposit: "bc1qdeposit"}, lnd: lndClient, satPerVb: 2, liquidity: fakeLiquidity{}}
	orig := &db.Transaction{
		ID: 1, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexBisq,
		CexBitcoinAmount: 0.01, DexOfferCreation: metaFor("hodlhodl"),
	}
	if err := w.relayToDEX(context.Background(), orig); err == nil {
		t.Fatal("expected finish persist failure")
	}
	if lndClient.sendCalls != 1 {
		t.Fatalf("sendCalls = %d, want 1", lndClient.sendCalls)
	}

	t.Run("unlabeled legacy intent never falls through to another send", func(t *testing.T) {
		resumed := resumeRow(t, store, orig)
		meta, err := db.ParseDexOfferCreation(resumed.DexOfferCreation)
		if err != nil {
			t.Fatal(err)
		}
		raw := meta.Execution[relayIntentKey].(map[string]any)
		if raw["label"] != lndClient.lastLabel || lndClient.lastLabel == "" {
			t.Fatal("wallet label does not match persisted intent")
		}
		delete(raw, "label")
		resumed.DexOfferCreation, err = db.MarshalDexOfferCreation(meta)
		if err != nil {
			t.Fatal(err)
		}
		w.repo = &scriptStore{}
		if err := w.relayToDEX(context.Background(), resumed); err == nil || resumed.Status != db.StatusDexTakenFundingNeedsReview || lndClient.sendCalls != 1 {
			t.Fatalf("legacy intent not parked: %v", err)
		}
	})

	t.Run("history proves the send, relay completes without resend", func(t *testing.T) {
		resumed := resumeRow(t, store, orig)
		healed := &scriptStore{}
		rlnd := &reconcileLND{fakeLND: lndClient, findTxid: "txid-deadbeef", findFound: true}
		w.repo, w.lnd = healed, rlnd
		if err := w.relayToDEX(context.Background(), resumed); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if lndClient.sendCalls != 1 {
			t.Fatalf("sendCalls = %d, want still 1 (no resend)", lndClient.sendCalls)
		}
		if resumed.Status != db.StatusDexPositionTaken {
			t.Fatalf("status = %s, want %s", resumed.Status, db.StatusDexPositionTaken)
		}
		if got := relayOutcome(t, resumed).TxID; got != "txid-deadbeef" {
			t.Fatalf("relay txid = %q, want reconciled txid", got)
		}
	})

	t.Run("no matching send, parks without resend", func(t *testing.T) {
		resumed := resumeRow(t, store, orig)
		healed := &scriptStore{}
		sendsBefore := lndClient.sendCalls
		rlnd := &reconcileLND{fakeLND: lndClient}
		w.repo, w.lnd = healed, rlnd
		err := w.relayToDEX(context.Background(), resumed)
		if err == nil || !strings.Contains(err.Error(), "refusing to auto-resend") {
			t.Fatalf("err = %v, want refusal to auto-resend", err)
		}
		if lndClient.sendCalls != sendsBefore {
			t.Fatalf("sendCalls = %d, want still %d (no resend)", lndClient.sendCalls, sendsBefore)
		}
		if resumed.Status != db.StatusDexTakenFundingNeedsReview {
			t.Fatalf("status = %s, want %s", resumed.Status, db.StatusDexTakenFundingNeedsReview)
		}
	})

	t.Run("history lookup unavailable, parks without resend", func(t *testing.T) {
		resumed := resumeRow(t, store, orig)
		healed := &scriptStore{}
		sendsBefore := lndClient.sendCalls
		w.repo, w.lnd = healed, lndClient // plain fakeLND has no history methods
		err := w.relayToDEX(context.Background(), resumed)
		if err == nil || !strings.Contains(err.Error(), "refusing to auto-resend") {
			t.Fatalf("err = %v, want refusal to auto-resend", err)
		}
		if lndClient.sendCalls != sendsBefore {
			t.Fatalf("sendCalls = %d, want still %d (no resend)", lndClient.sendCalls, sendsBefore)
		}
		if resumed.Status != db.StatusDexTakenFundingNeedsReview {
			t.Fatalf("status = %s, want %s", resumed.Status, db.StatusDexTakenFundingNeedsReview)
		}
	})
}

// Lightning resumes reconcile by payment hash: only SUCCEEDED completes, every
// other outcome parks without a second payment. Re-Take must not wipe the
// recorded intent.
func TestRelayLightningResumeReconcilesByPaymentHash(t *testing.T) {
	dbErr := errors.New("db outage")
	cases := []struct {
		name       string
		status     string
		found      bool
		wantStatus db.TransactionStatus
	}{
		{"succeeded completes", "SUCCEEDED", true, db.StatusDexPositionTaken},
		{"in-flight parks", "IN_FLIGHT", true, db.StatusDexTakenFundingNeedsReview},
		{"failed parks", "FAILED", true, db.StatusDexTakenFundingNeedsReview},
		{"unknown parks", "NOT_FOUND", false, db.StatusDexTakenFundingNeedsReview},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			events := []string{}
			lndClient := &fakeLND{}
			store := &scriptStore{fail: map[int]error{3: dbErr, 4: dbErr}}
			w := &Worker{repo: store, taker: fakeTaker{invoice: "lnbc1test", events: &events}, lnd: lndClient, satPerVb: 2, liquidity: fakeLiquidity{events: &events}}
			orig := &db.Transaction{
				ID: 7, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexRoboSats,
				CexBitcoinAmount: 0.01, DexOfferCreation: metaFor("robosats"),
			}
			if err := w.relayToDEX(context.Background(), orig); err == nil {
				t.Fatal("expected finish persist failure")
			}
			if lndClient.payCalls != 1 {
				t.Fatalf("payCalls = %d, want 1", lndClient.payCalls)
			}

			resumed := resumeRow(t, store, orig)
			healed := &scriptStore{}
			rlnd := &reconcileLND{fakeLND: lndClient, payStatus: c.status, payFound: c.found}
			w.repo, w.lnd = healed, rlnd
			takesBefore := len(events)
			err := w.relayToDEX(context.Background(), resumed)
			if c.wantStatus == db.StatusDexPositionTaken && err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if c.wantStatus != db.StatusDexPositionTaken && (err == nil || !strings.Contains(err.Error(), "refusing to auto-resend")) {
				t.Fatalf("err = %v, want refusal to auto-resend", err)
			}
			if lndClient.payCalls != 1 {
				t.Fatalf("payCalls = %d, want still 1 (no second payment)", lndClient.payCalls)
			}
			if len(events) != takesBefore {
				t.Fatalf("resume re-ran take/liquidity steps: %v", events)
			}
			if resumed.Status != c.wantStatus {
				t.Fatalf("status = %s, want %s", resumed.Status, c.wantStatus)
			}
			if c.wantStatus == db.StatusDexPositionTaken {
				if got := relayOutcome(t, resumed).PaymentHash; got != "hash" {
					t.Fatalf("relay payment_hash = %q, want reconciled hash", got)
				}
			}
		})
	}
}

// A venue-notification failure after the broadcast must park WITH the receipt,
// not drop the txid.
func TestRelayPostBroadcastReportFailurePreservesReceipt(t *testing.T) {
	lndClient := &fakeLND{}
	w := &Worker{
		repo:      fakeStore{},
		taker:     reportingTaker{fakeTaker: fakeTaker{deposit: "bc1qdeposit"}, reportErr: errors.New("bisq2: confirm btc sent: daemon down")},
		lnd:       lndClient,
		satPerVb:  2,
		liquidity: fakeLiquidity{},
	}
	tx := &db.Transaction{
		ID: 3, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexBisq2,
		CexBitcoinAmount: 0.01, DexOfferCreation: metaFor("bisq2"),
	}
	if err := w.relayToDEX(t.Context(), tx); err != nil || lndClient.sendCalls != 0 {
		t.Fatalf("before fiat: %v", err)
	}
	confirmEasyFiat(t, tx)
	err := w.DeliverBisqEasy(context.Background(), tx)
	if err == nil || !strings.Contains(err.Error(), "daemon down") {
		t.Fatalf("err = %v, want report failure", err)
	}
	if tx.Status != db.StatusDexTakenFundingNeedsReview {
		t.Fatalf("status = %s, want %s", tx.Status, db.StatusDexTakenFundingNeedsReview)
	}
	if got := relayOutcome(t, tx).TxID; got != "txid-deadbeef" {
		t.Fatalf("relay txid = %q, want broadcast receipt preserved", got)
	}
	if tx.StatusReason == nil || !strings.Contains(*tx.StatusReason, "txid-deadbeef") {
		t.Fatalf("status reason = %v, want receipt in reason", tx.StatusReason)
	}
	if !db.HasRelayCompleted(tx.CexToDexWithdrawalTxDetails) {
		t.Fatal("relay details should record the completed broadcast")
	}
}

// A finish-persist failure with a recovered DB parks with the receipt on the
// next write instead of losing the txid.
func TestRelayFinishFailureParksWithReceipt(t *testing.T) {
	lndClient := &fakeLND{}
	store := &scriptStore{fail: map[int]error{4: errors.New("db outage")}}
	w := &Worker{repo: store, taker: fakeTaker{deposit: "bc1qdeposit"}, lnd: lndClient, satPerVb: 2, liquidity: fakeLiquidity{}}
	tx := &db.Transaction{
		ID: 5, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexBisq,
		CexBitcoinAmount: 0.01, DexOfferCreation: metaFor("hodlhodl"),
	}
	err := w.relayToDEX(context.Background(), tx)
	if err == nil || !strings.Contains(err.Error(), "persist relay receipt") {
		t.Fatalf("err = %v, want persist relay receipt failure", err)
	}
	if tx.Status != db.StatusDexTakenFundingNeedsReview {
		t.Fatalf("status = %s, want %s", tx.Status, db.StatusDexTakenFundingNeedsReview)
	}
	if got := relayOutcome(t, tx).TxID; got != "txid-deadbeef" {
		t.Fatalf("relay txid = %q, want broadcast receipt preserved", got)
	}
}

// The intent survives the DexOfferCreation JSON round-trip with its amount and
// target intact.
func TestRelayIntentSurvivesJSONRoundTrip(t *testing.T) {
	w := &Worker{repo: fakeStore{}}
	tx := &db.Transaction{ID: 11, DexOfferCreation: metaFor("hodlhodl")}
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := w.persistRelayIntent(tx, &meta, "bc1qdeposit", "", "", db.CexToDexRelayDetails{AmountSat: 1000000, SatPerVbyte: 2}, "saved-relay"); err != nil {
		t.Fatalf("persist: %v", err)
	}
	reparsed, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	intent, ok := relayIntentFromExecution(reparsed.Execution)
	if !ok {
		t.Fatal("recorded intent lost in JSON round-trip")
	}
	if intent.Label == "" || intent.Method != "onchain" || intent.Address != "bc1qdeposit" || intent.AmountSat != 1000000 {
		t.Fatalf("intent = %+v, want onchain bc1qdeposit 1000000", intent)
	}
	if _, ok := relayIntentFromExecution(nil); ok {
		t.Fatal("nil execution must not report an intent")
	}
}

type lockedRelayStore struct {
	scriptStore
	mu sync.Mutex
}

func (s *lockedRelayStore) LockExecution(context.Context) (func(), error) {
	if !s.mu.TryLock() {
		return nil, db.ErrExecutionBusy
	}
	return s.mu.Unlock, nil
}
func (s *lockedRelayStore) GetTransaction(uint) (*db.Transaction, error) {
	latest := s.saved[len(s.saved)-1]
	return &latest, nil
}

func TestRelayReloadsStaleSnapshotsBeforeSend(t *testing.T) {
	for _, crash := range []bool{false, true} {
		tx := db.Transaction{ID: 1, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexHodlHodl, CexBitcoinAmount: .01, DexOfferCreation: metaFor("hodlhodl")}
		store := &lockedRelayStore{scriptStore: scriptStore{saved: []db.Transaction{tx}}}
		if crash {
			store.fail = map[int]error{4: errors.New("outage"), 5: errors.New("outage")}
		}
		wallet := &reconcileLND{fakeLND: &fakeLND{}, findTxid: "txid-deadbeef", findFound: true}
		worker := &Worker{repo: store, taker: fakeTaker{deposit: "deposit"}, lnd: wallet, satPerVb: 2, liquidity: fakeLiquidity{}}
		stale := tx
		if err := worker.process(context.Background(), &tx); (err != nil) != crash {
			t.Fatalf("first worker: %v", err)
		}
		if err := worker.process(context.Background(), &stale); err != nil {
			t.Fatalf("second worker: %v", err)
		}
		if wallet.sendCalls != 1 {
			t.Fatalf("stale worker sent %d times", wallet.sendCalls)
		}
	}
}

type preloadedWallet struct{ fakeLND }

func (*preloadedWallet) ConfirmedBalanceForAddress(context.Context, string) (int64, error) {
	return 1_000_000, nil
}
func TestExistingWalletBalanceCannotConfirmWithdrawal(t *testing.T) {
	tx := db.Transaction{ID: 1, Status: db.StatusCexCryptoWithdrawalInitiated, Dex: db.DexHodlHodl, CexBitcoinAmount: .01, HubAddress: "old", DexOfferCreation: metaFor("hodlhodl")}
	store := &scriptStore{}
	w := Worker{repo: store, lnd: &preloadedWallet{}}
	if err := w.confirmWithdrawal(context.Background(), &tx); err == nil || tx.Status != db.StatusCexCryptoWithdrawalInitiated || store.calls != 0 {
		t.Fatal("old funds were attributed to this withdrawal")
	}
}
func TestAuditEasy(t *testing.T) {
	for _, test := range []struct {
		name, address, invoice, amount string
		valid                          bool
	}{
		{"onchain", "bc1qdeposit", "", "", true},
		{"lightning", "", "lnbc1test", "1000000", true},
		{"wrong invoice amount", "", "lnbc1test", "999999", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			wallet := &fakeLND{decodedSat: test.amount}
			w := &Worker{repo: fakeStore{}, taker: reportingTaker{fakeTaker: fakeTaker{deposit: test.address, invoice: test.invoice}}, lnd: wallet, satPerVb: 2, liquidity: fakeLiquidity{}}
			tx := &db.Transaction{ID: 3, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexBisq2, CexBitcoinAmount: .01, DexOfferCreation: metaFor("bisq2")}
			if test.invoice != "" {
				meta, _ := db.ParseDexOfferCreation(tx.DexOfferCreation)
				meta.ResolvedRoute.Settlement = "onchain_swap"
				meta.ResolvedRoute.RoutingFeeAllowanceSat = 100
				tx.DexOfferCreation, _ = db.MarshalDexOfferCreation(meta)
			}
			if err := w.relayToDEX(t.Context(), tx); err != nil || tx.Status != db.StatusDexPositionTaken || wallet.sendCalls+wallet.payCalls != 0 {
				t.Fatalf("take before fiat: %v, %s", err, tx.Status)
			}
			confirmEasyFiat(t, tx)
			evidence := tx.DexFiatArrival
			tx.DexFiatArrival = nil
			if err := w.DeliverBisqEasy(t.Context(), tx); err == nil || wallet.sendCalls+wallet.payCalls != 0 {
				t.Fatal("missing fiat proof allowed delivery")
			}
			tx.DexFiatArrival = evidence
			err := w.DeliverBisqEasy(t.Context(), tx)
			if !test.valid {
				if err == nil || wallet.sendCalls+wallet.payCalls != 0 {
					t.Fatal("wrong amount allowed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
			if err != nil || !meta.HasBisqEasyDelivery(tx.CexToDexWithdrawalTxDetails) {
				t.Fatalf("missing proof after delivery: %v", err)
			}
			if err = w.DeliverBisqEasy(t.Context(), tx); err != nil || wallet.sendCalls+wallet.payCalls != 1 {
				t.Fatalf("replayed delivery: %v", err)
			}
		})
	}
}

func TestAuditEasyTakeRetry(t *testing.T) {
	events := []string{}
	store := &scriptStore{fail: map[int]error{2: errors.New("lost take receipt")}}
	w := &Worker{repo: store, taker: fakeTaker{events: &events}}
	tx := &db.Transaction{ID: 3, Status: db.StatusCexCryptoWithdrawalArrived, Dex: db.DexBisq2, CexBitcoinAmount: .01, DexOfferCreation: metaFor("bisq2")}
	if err := w.relayToDEX(t.Context(), tx); err == nil {
		t.Fatal("missing receipt error")
	}
	resumed := resumeRow(t, store, tx)
	if err := w.relayToDEX(t.Context(), resumed); err == nil || resumed.Status != db.StatusDexTakenFundingNeedsReview || len(events) != 1 {
		t.Fatalf("retry: %v, %s, %v", err, resumed.Status, events)
	}
}

func confirmEasyFiat(t *testing.T, tx *db.Transaction) {
	t.Helper()
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		t.Fatal(err)
	}
	meta.Execution["bisq2_fiat_confirmed"] = meta.ContractID()
	tx.DexOfferCreation, err = db.MarshalDexOfferCreation(meta)
	if err != nil {
		t.Fatal(err)
	}
	tx.Status = db.StatusDexFiatHasArrived
	tx.DexFiatArrival, _ = json.Marshal(db.ManualFiatEvidence{AccountID: 1, Source: db.ManualFiatSource, Operator: "test", Timestamp: time.Now().UTC()})
}

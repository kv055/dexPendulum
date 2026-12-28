package dexrelay

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexaccount"
	lnd "dexTakerController/internal/wallethub"
)

// fakeStore is a no-op txStore for the relay routing tests.
type fakeStore struct{}

func (fakeStore) GetTransactionsByStatuses([]db.TransactionStatus, string) ([]db.Transaction, error) {
	return nil, nil
}
func (fakeStore) UpdateTransaction(*db.Transaction) error { return nil }

type fakeLiquidity struct {
	events *[]string
	err    error
}

func (f fakeLiquidity) PrepareOutbound(context.Context, string, uint, int64, int64) error {
	if f.events != nil {
		*f.events = append(*f.events, "prepare")
	}
	return f.err
}

type ambiguousLiquidityError struct{ error }

func (ambiguousLiquidityError) MayHaveMovedFunds() bool { return true }
func (f fakeLiquidity) Release(context.Context, string) error {
	if f.events != nil {
		*f.events = append(*f.events, "release")
	}
	return nil
}

// fakeTaker returns a fixed deposit/invoice from Take and ResolveDeposit.
type fakeTaker struct {
	deposit string
	invoice string
	events  *[]string
}

func (f fakeTaker) Take(_ context.Context, in dexaccount.OfferInput) (*dexaccount.TakeResult, error) {
	if f.events != nil {
		*f.events = append(*f.events, "take")
	}
	method := "MAIN_CHAIN"
	if f.invoice != "" {
		method = "LN"
	}
	return &dexaccount.TakeResult{
		Execution:      map[string]any{"requested_sats": dexaccount.BTCToSats(in.BTCAmount), "bitcoin_payment_method": method, "offer_id": in.OfferID, "exchange": in.Exchange, "trade_id": "t1", "volume_sat": dexaccount.BTCToSats(in.BTCAmount), "amount_sat": dexaccount.BTCToSats(in.BTCAmount)},
		DepositAddress: f.deposit,
		LNInvoice:      f.invoice,
	}, nil
}

func (f fakeTaker) ResolveDeposit(context.Context, string, map[string]any) (string, string, error) {
	return f.deposit, f.invoice, nil
}

// fakeLND records which relay primitive the worker invoked.
type fakeLND struct {
	sendCalls    int
	payCalls     int
	lastSendAddr string
	lastLabel    string
	events       *[]string
	decodedSat   string
}

func (f *fakeLND) SendOnChainWithLabel(ctx context.Context, addr string, amount, fee int64, label string) (string, error) {
	f.lastLabel = label
	return f.SendOnChain(ctx, addr, amount, fee)
}
func (f *fakeLND) SendOnChain(_ context.Context, addr string, _, _ int64) (string, error) {
	f.sendCalls++
	f.lastSendAddr = addr
	return "txid-deadbeef", nil
}
func (f *fakeLND) PayInvoice(context.Context, string, int64) (string, error) {
	f.payCalls++
	if f.events != nil {
		*f.events = append(*f.events, "pay")
	}
	return "payment-hash", nil
}
func (f *fakeLND) DecodeInvoice(context.Context, string) (*lnd.DecodedInvoice, error) {
	amount := f.decodedSat
	if amount == "" {
		amount = "1000000"
	}
	return &lnd.DecodedInvoice{Destination: "03dest", PaymentHash: "hash", NumSatoshis: amount, Timestamp: strconv.FormatInt(time.Now().Unix(), 10), Expiry: "3600"}, nil
}
func (f *fakeLND) ConfirmedBalanceForAddress(context.Context, string) (int64, error) { return 0, nil }

func metaFor(exchange string) json.RawMessage {
	sel, _ := json.Marshal(map[string]any{"offer_id": "offer-1", "exchange": exchange})
	settlement := "onchain_hub"
	if exchange == "bisq" {
		settlement = "onchain_direct"
	} else if exchange == "robosats" {
		settlement = "onchain_swap"
	}
	raw, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{SelectedOffer: sel, ResolvedRoute: &db.ResolvedRoute{ConfigVersion: 1, Provider: "binance", BTCAmount: 0.01, RequiredBTCLiquidity: 0.01, RequiredCapital: 1, Settlement: settlement, CostInputs: db.RouteCostInputs{MinerFeeBTC: .000006}}})
	return raw
}

// TestRelayToDEX_RoutesByMethod asserts the worker forwards funds per route: direct
// (bisq v1) sends nothing, hub forwards on-chain to the resolved deposit address, and
// swap (robosats) pays the hold invoice over Lightning.
func TestRelayToDEX_RoutesByMethod(t *testing.T) {
	cases := []struct {
		name           string
		exchange       string
		taker          fakeTaker
		preDestination string // destination_address already on the row (direct route)
		wantSend       int
		wantPay        int
		wantSendAddr   string
		wantMethod     string
		wantDestAddr   string
	}{
		{
			name:           "direct bisq v1 sends nothing",
			exchange:       "bisq",
			taker:          fakeTaker{},
			preDestination: "bc1qbisqwallet",
			wantSend:       0,
			wantPay:        0,
			wantMethod:     "direct",
			wantDestAddr:   "bc1qbisqwallet",
		},
		{
			name:         "hub forwards on-chain to deposit",
			exchange:     "hodlhodl",
			taker:        fakeTaker{deposit: "bc1qdeposit"},
			wantSend:     1,
			wantPay:      0,
			wantSendAddr: "bc1qdeposit",
			wantMethod:   "onchain",
			wantDestAddr: "bc1qdeposit",
		},
		{
			name:       "swap pays the hold invoice",
			exchange:   "robosats",
			taker:      fakeTaker{invoice: "lnbc1test"},
			wantSend:   0,
			wantPay:    1,
			wantMethod: "lightning",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lnd := &fakeLND{}
			w := &Worker{
				repo:      fakeStore{},
				taker:     c.taker,
				lnd:       lnd,
				satPerVb:  2,
				liquidity: fakeLiquidity{},
			}
			tx := &db.Transaction{
				ID:                 1,
				Status:             db.StatusCexCryptoWithdrawalArrived,
				Dex:                db.DexBisq,
				CexBitcoinAmount:   0.01,
				DestinationAddress: c.preDestination,
				DexOfferCreation:   metaFor(c.exchange),
			}

			if err := w.relayToDEX(context.Background(), tx); err != nil {
				t.Fatalf("relayToDEX: %v", err)
			}

			if lnd.sendCalls != c.wantSend {
				t.Errorf("SendOnChain calls = %d, want %d", lnd.sendCalls, c.wantSend)
			}
			if lnd.payCalls != c.wantPay {
				t.Errorf("PayInvoice calls = %d, want %d", lnd.payCalls, c.wantPay)
			}
			if c.wantSendAddr != "" && lnd.lastSendAddr != c.wantSendAddr {
				t.Errorf("SendOnChain addr = %q, want %q", lnd.lastSendAddr, c.wantSendAddr)
			}
			if c.wantDestAddr != "" && tx.DestinationAddress != c.wantDestAddr {
				t.Errorf("DestinationAddress = %q, want %q", tx.DestinationAddress, c.wantDestAddr)
			}
			if tx.Status != db.StatusDexPositionTaken {
				t.Errorf("status = %s, want %s", tx.Status, db.StatusDexPositionTaken)
			}

			var relay db.CexToDexRelayDetails
			if err := json.Unmarshal(tx.CexToDexWithdrawalTxDetails, &relay); err != nil {
				t.Fatalf("unmarshal relay details: %v", err)
			}
			if relay.PaymentMethod != c.wantMethod {
				t.Errorf("relay payment_method = %q, want %q", relay.PaymentMethod, c.wantMethod)
			}
		})
	}
}

func TestRelayToDEXPreparesBeforeTakeAndBlocksOversizedInvoice(t *testing.T) {
	events := []string{}
	lndClient := &fakeLND{events: &events, decodedSat: "1000001"}
	w := &Worker{
		repo:      fakeStore{},
		taker:     fakeTaker{invoice: "lnbc1test", events: &events},
		lnd:       lndClient,
		liquidity: fakeLiquidity{events: &events},
		satPerVb:  2,
	}
	tx := &db.Transaction{
		ID:               9,
		Status:           db.StatusCexCryptoWithdrawalArrived,
		Dex:              db.DexRoboSats,
		CexBitcoinAmount: 0.0101,
		DexOfferCreation: metaFor("robosats"),
	}
	if err := w.relayToDEX(context.Background(), tx); err == nil {
		t.Fatal("expected oversized invoice to require review")
	}
	if tx.Status != db.StatusDexTakenFundingNeedsReview || lndClient.payCalls != 0 {
		t.Fatalf("status=%s payCalls=%d", tx.Status, lndClient.payCalls)
	}
	want := []string{"prepare", "take", "release"}
	if len(events) != len(want) {
		t.Fatalf("events=%v want=%v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events=%v want=%v", events, want)
		}
	}
}

func TestRelayToDEXParksAmbiguousLiquidityPreparation(t *testing.T) {
	events := []string{}
	w := &Worker{
		repo:  fakeStore{},
		taker: fakeTaker{invoice: "lnbc1test", events: &events},
		lnd:   &fakeLND{},
		liquidity: fakeLiquidity{
			events: &events,
			err:    ambiguousLiquidityError{errors.New("swap settlement unknown")},
		},
	}
	tx := &db.Transaction{
		ID:               10,
		Status:           db.StatusCexCryptoWithdrawalArrived,
		Dex:              db.DexRoboSats,
		CexBitcoinAmount: 0.01,
		DexOfferCreation: metaFor("robosats"),
	}

	if err := w.relayToDEX(context.Background(), tx); err == nil {
		t.Fatal("expected ambiguous liquidity preparation failure")
	}
	if tx.Status != db.StatusLiquidityPreparationNeedsReview {
		t.Fatalf("status = %q, want %q", tx.Status, db.StatusLiquidityPreparationNeedsReview)
	}
	if tx.StatusReason == nil || *tx.StatusReason != "swap settlement unknown" {
		t.Fatalf("status reason = %v", tx.StatusReason)
	}
	if len(events) != 1 || events[0] != "prepare" {
		t.Fatalf("events = %v, want preparation only", events)
	}
}

func (fakeStore) LockExecution(context.Context) (func(), error) { return func() {}, nil }
func (fakeStore) GetTransaction(uint) (*db.Transaction, error) {
	return nil, errors.New("missing transaction")
}

type durableRoboTaker struct {
	prepared bool
	pass     int
	events   *[]string
}

func (d *durableRoboTaker) RoboSatsLiquidityPrepared(_ context.Context, _ uint64, mark bool) (bool, error) {
	if mark {
		d.prepared = true
	}
	return d.prepared, nil
}

func (d *durableRoboTaker) Take(_ context.Context, in dexaccount.OfferInput) (*dexaccount.TakeResult, error) {
	d.pass++
	if d.events != nil {
		*d.events = append(*d.events, "take")
	}
	if d.pass == 1 {
		return nil, context.DeadlineExceeded
	}
	return &dexaccount.TakeResult{
		Execution: map[string]any{
			"exchange":        "robosats",
			"offer_id":        in.OfferID,
			"position_id":     in.OfferID,
			"coordinator_id":  "lake",
			"robosats_funded": true,
			"payment_hash":    "escrow-hash",
			"amount_sat":      int64(100100),
		},
	}, nil
}

func (d *durableRoboTaker) ResolveDeposit(context.Context, string, map[string]any) (string, string, error) {
	return "", "", nil
}

func TestRelayDurableRoboSatsKeepsReservationAcrossTimeoutPassAndReleasesOnCompletion(t *testing.T) {
	events := []string{}
	sel, _ := json.Marshal(map[string]any{"offer_id": "42", "exchange": "robosats", "venue_coordinator_id": "lake", "quote_id": "q-1"})
	meta, _ := db.MarshalDexOfferCreation(db.DexOfferMeta{
		SelectedOffer: sel,
		ResolvedRoute: &db.ResolvedRoute{ConfigVersion: 1, Provider: "binance", BTCAmount: 0.001, RequiredBTCLiquidity: 0.001031, RequiredCapital: 100, Settlement: "onchain_swap"},
	})
	tx := &db.Transaction{
		ID:               42,
		Status:           db.StatusCexCryptoWithdrawalArrived,
		Dex:              db.DexRoboSats,
		CexBitcoinAmount: 0.001031,
		DexOfferCreation: meta,
	}
	taker := &durableRoboTaker{events: &events}
	w := &Worker{
		repo:      fakeStore{},
		taker:     taker,
		lnd:       &fakeLND{},
		liquidity: fakeLiquidity{events: &events},
		satPerVb:  2,
	}

	// Pass 1: PrepareOutbound runs, Take yields on 45s timeout -> reservation MUST NOT be released yet.
	if err := w.relayToDEX(context.Background(), tx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pass 1 err = %v, want context.DeadlineExceeded", err)
	}
	if len(events) != 2 || events[0] != "prepare" || events[1] != "take" {
		t.Fatalf("pass 1 events = %v, want [prepare take] (reservation kept across timeout)", events)
	}

	// Pass 2: already prepared -> skips PrepareOutbound, Take completes funding -> reservation IS released.
	if err := w.relayToDEX(context.Background(), tx); err != nil {
		t.Fatalf("pass 2 err = %v", err)
	}
	want := []string{"prepare", "take", "take", "release"}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events = %v, want %v", events, want)
		}
	}
	if tx.Status != db.StatusDexPositionTaken {
		t.Fatalf("status = %s, want %s", tx.Status, db.StatusDexPositionTaken)
	}
}

func (f *fakeLND) PrepareFunding(_ context.Context, a string, sats, _, _ uint64, _ time.Time) (*lnd.PreparedFunding, error) {
	return &lnd.PreparedFunding{Address: a, TxID: "txid-deadbeef", AmountSats: sats, FeeSats: 300}, nil
}
func (f *fakeLND) PublishPreparedFundingWithLabel(ctx context.Context, p lnd.PreparedFunding, label string, _ time.Time) error {
	_, err := f.SendOnChainWithLabel(ctx, p.Address, int64(p.AmountSats), 2, label)
	return err
}
func (*fakeLND) ReleasePreparedFunding(context.Context, lnd.PreparedFunding) {}

package lnd

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"google.golang.org/protobuf/proto"
)

func TestPreparedFundingChecksCapBeforeSignAndSeparatesPublish(t *testing.T) {
	a, _ := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.MainNetParams)
	script, _ := txscript.PayToAddrScript(a)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(10000, script))
	p, _ := psbt.NewFromUnsignedTx(tx)
	p.Inputs[0].WitnessUtxo = wire.NewTxOut(10500, script)
	var funded, raw bytes.Buffer
	if err := errors.Join(p.Serialize(&funded), tx.Serialize(&raw)); err != nil {
		t.Fatal(err)
	}
	lease := &FundingLease{Id: bytes.Repeat([]byte{7}, 32), Outpoint: &lnrpc.OutPoint{TxidStr: "in", OutputIndex: 3}}
	for name, tc := range map[string]struct {
		cap     uint64
		expires time.Duration
		signed  []byte
		sign    int
	}{
		"success":               {500, time.Hour, raw.Bytes(), 1},
		"fee over cap":          {499, time.Hour, raw.Bytes(), 0},
		"lease ends too early":  {500, time.Second, raw.Bytes(), 0},
		"signer changed the tx": {500, time.Hour, changedTx(t, tx), 1},
		"trailing signed data":  {500, time.Hour, append(bytes.Clone(raw.Bytes()), 0), 1},
	} {
		t.Run(name, func(t *testing.T) {
			signed, published, released := 0, 0, 0
			lease.Expiration = uint64(time.Now().Add(tc.expires).Unix())
			c := fakeServer{unary: func(_ context.Context, method string, req any) (any, error) {
				switch r := req.(type) {
				case *walletrpc.FundPsbtRequest:
					if r.MinConfs != 1 || r.SpendUnconfirmed || r.GetSatPerVbyte() != 2 || r.GetRaw().GetOutputs()[a.EncodeAddress()] != 10000 || len(r.GetRaw().GetOutputs()) != 1 {
						t.Errorf("fund request = %v", r)
					}
					return &walletrpc.FundPsbtResponse{FundedPsbt: funded.Bytes(), ChangeOutputIndex: -1, LockedUtxos: []*walletrpc.UtxoLease{lease}}, nil
				case *walletrpc.FinalizePsbtRequest:
					signed++
					if !bytes.Equal(r.FundedPsbt, funded.Bytes()) {
						t.Error("signed something else than the checked PSBT")
					}
					return &walletrpc.FinalizePsbtResponse{RawFinalTx: tc.signed}, nil
				case *walletrpc.ReleaseOutputRequest:
					released++
					if !bytes.Equal(r.Id, lease.Id) || !proto.Equal(r.Outpoint, lease.Outpoint) {
						t.Errorf("released a foreign lease: %v", r)
					}
					return &walletrpc.ReleaseOutputResponse{}, nil
				case *walletrpc.Transaction:
					published++
					if !bytes.Equal(r.TxHex, raw.Bytes()) || r.Label != "bisq-funding" {
						t.Errorf("publish request = %v", r)
					}
					return &walletrpc.PublishResponse{}, nil
				case *walletrpc.GetTransactionRequest:
					return &lnrpc.Transaction{TxHash: r.Txid}, nil
				}
				return nil, unexpected(t, method)
			}}.client(t)
			deadline := time.Now().Add(time.Minute)
			prepared, err := c.PrepareFunding(t.Context(), a.EncodeAddress(), 10000, tc.cap, 2, deadline)
			if name != "success" {
				if err == nil || signed != tc.sign || published != 0 || released != 1 {
					t.Fatalf("err=%v signed=%d published=%d released=%d", err, signed, published, released)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if signed != 1 || published != 0 || released != 0 || prepared.FeeSats != 500 || prepared.TxID != tx.TxHash().String() {
				t.Fatalf("not separate preparation: %+v", prepared)
			}
			if err := c.PublishPreparedFunding(t.Context(), *prepared, time.Now().Add(-time.Second)); err == nil {
				t.Fatal("expired publish accepted")
			}
			if err := c.PublishPreparedFunding(t.Context(), *prepared, deadline); err != nil {
				t.Fatal(err)
			}
			if ok, err := c.PreparedFundingPublished(t.Context(), *prepared); err != nil || !ok {
				t.Fatalf("recovery: %v %v", ok, err)
			}
			if published != 1 {
				t.Fatalf("reconciliation repeated broadcast %d", published)
			}
		})
	}
}

func changedTx(t *testing.T, tx *wire.MsgTx) []byte {
	changed := tx.Copy()
	changed.TxOut[0].Value--
	var raw bytes.Buffer
	if err := changed.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

func TestPublishErrorIsReported(t *testing.T) {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1, nil))
	var raw bytes.Buffer
	if err := tx.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	c := fakeServer{unary: func(context.Context, string, any) (any, error) {
		return &walletrpc.PublishResponse{PublishError: "output already spent"}, nil
	}}.client(t)
	p := PreparedFunding{TxID: tx.TxHash().String(), RawTx: base64.StdEncoding.EncodeToString(raw.Bytes())}
	err := c.PublishPreparedFundingWithLabel(t.Context(), p, "", time.Now().Add(time.Minute))
	if err == nil || !strings.Contains(err.Error(), "output already spent") {
		t.Fatalf("publish error = %v", err)
	}
}

type testTradeFunder struct {
	prepared              PreparedFunding
	releases, publishes   int
	failPublish, recorded bool
}

func (w *testTradeFunder) PrepareFunding(context.Context, string, uint64, uint64, uint64, time.Time) (*PreparedFunding, error) {
	return &w.prepared, nil
}
func (w *testTradeFunder) ReleasePreparedFunding(context.Context, PreparedFunding) { w.releases++ }
func (w *testTradeFunder) PublishPreparedFundingWithLabel(_ context.Context, p PreparedFunding, label string, _ time.Time) error {
	w.publishes++
	if !w.recorded || p.TxID != w.prepared.TxID || label != "trade" {
		return fmt.Errorf("unrecorded broadcast")
	}
	if w.failPublish {
		return context.DeadlineExceeded
	}
	return nil
}
func TestTradeFundingBeforeAndAfterPublish(t *testing.T) {
	for _, scenario := range []string{"wrong address", "wrong amount", "fee over cap", "missing ID", "record failed", "lost response", "success"} {
		t.Run(scenario, func(t *testing.T) {
			w := &testTradeFunder{prepared: PreparedFunding{Address: "dest", AmountSats: 100000, FeeSats: 300, TxID: "signed"}}
			switch scenario {
			case "wrong address":
				w.prepared.Address = "other"
			case "wrong amount":
				w.prepared.AmountSats++
			case "fee over cap":
				w.prepared.FeeSats++
			case "missing ID":
				w.prepared.TxID = ""
			case "lost response":
				w.failPublish = true
			}
			p, err := FundTrade(t.Context(), w, "dest", 100000, 300, 2, "trade", func(p PreparedFunding) error {
				if scenario == "record failed" {
					return fmt.Errorf("database unavailable")
				}
				w.recorded = true
				return nil
			})
			if (err == nil) != (scenario == "success") || (p != nil) != (err == nil) {
				t.Fatalf("unexpected funding result: %v, %v", p, err)
			}
			if scenario == "success" || scenario == "lost response" {
				if w.releases != 0 || w.publishes != 1 || !w.recorded {
					t.Fatal("missing intent or discarded a possibly broadcast payment")
				}
			} else if w.releases != 1 || w.publishes != 0 || w.recorded {
				t.Fatal("unpublished inputs not released or invalid spend accepted")
			}
		})
	}
}

package bitcoin

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func TestProveFunding(t *testing.T) {
	a, _ := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.MainNetParams)
	script, _ := txscript.PayToAddrScript(a)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1200, script))
	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		amount       uint64
		hash, status string
		tip          int
		wantErr      bool
		waiting      bool
	}{
		{"valid", 1200, tx.TxHash().String(), `{"confirmed":true,"block_height":99}`, 100, false, false},
		{"short", 1201, tx.TxHash().String(), `{"confirmed":true,"block_height":99}`, 100, true, false},
		{"wrong hash", 1200, strings.Repeat("0", 64), `{"confirmed":true,"block_height":99}`, 100, true, false},
		{"unconfirmed", 1200, tx.TxHash().String(), `{"confirmed":false}`, 100, true, true},
		{"one confirmation", 1200, tx.TxHash().String(), `{"confirmed":true,"block_height":100}`, 100, true, true},
		{"future height", 1200, tx.TxHash().String(), `{"confirmed":true,"block_height":101}`, 100, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/hex"):
					fmt.Fprint(w, hex.EncodeToString(buf.Bytes()))
				case strings.HasSuffix(r.URL.Path, "/status"):
					fmt.Fprint(w, tc.status)
				default:
					fmt.Fprint(w, tc.tip)
				}
			}))
			defer srv.Close()
			f := &NetworkDataFetcher{client: srv.Client(), baseURL: srv.URL}
			p, err := f.ProveFunding(context.Background(), tc.hash, a.EncodeAddress(), tc.amount, 2)
			if (err != nil) != tc.wantErr {
				t.Fatalf("proof=%+v error=%v", p, err)
			}
			if tc.name == "valid" {
				if _, err := f.ProveRefund(context.Background(), tc.hash, a.EncodeAddress(), tc.amount, strings.Repeat("0", 64)); err != nil {
					t.Fatal(err)
				}
				if _, err := f.ProveRefund(context.Background(), tc.hash, a.EncodeAddress(), tc.amount, strings.Repeat("1", 64)); err == nil {
					t.Fatal("unrelated payout accepted as escrow return")
				}
			}
			if tc.waiting && !errors.Is(err, ErrFundingUnconfirmed) {
				t.Fatal(err)
			}
		})
	}
}

func TestProveFundingNormalizesUppercaseTxidAndPrefersCoreRPC(t *testing.T) {
	a, _ := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.MainNetParams)
	script, _ := txscript.PayToAddrScript(a)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(2500, script))
	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		t.Fatal(err)
	}
	txHex := hex.EncodeToString(buf.Bytes())
	upperHash := strings.ToUpper(tx.TxHash().String())

	t.Run("prefers local Core RPC without hitting mempool.space", func(t *testing.T) {
		mempoolHits := 0
		mempoolSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mempoolHits++
			http.Error(w, "should not be called", http.StatusInternalServerError)
		}))
		defer mempoolSrv.Close()

		coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"hex":           txHex,
					"confirmations": 3,
				},
			})
		}))
		defer coreSrv.Close()

		f := (&NetworkDataFetcher{client: mempoolSrv.Client(), baseURL: mempoolSrv.URL}).
			WithCoreRPC(NewCoreRPCClient(coreSrv.URL, "user", "pass"))
		proof, err := f.ProveFunding(context.Background(), upperHash, a.EncodeAddress(), 2500, 2)
		if err != nil {
			t.Fatalf("ProveFunding via Core RPC: %v", err)
		}
		if proof.TxID != tx.TxHash().String() || proof.Confirmations != 3 || proof.AmountSats != 2500 {
			t.Fatalf("proof = %+v", proof)
		}
		if mempoolHits != 0 {
			t.Fatalf("mempoolHits = %d, want 0", mempoolHits)
		}
	})

	t.Run("falls back to mempool.space on pruned Core RPC -5 miss", func(t *testing.T) {
		mempoolSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/hex"):
				fmt.Fprint(w, txHex)
			case strings.HasSuffix(r.URL.Path, "/status"):
				fmt.Fprint(w, `{"confirmed":true,"block_height":99}`)
			default:
				fmt.Fprint(w, 100)
			}
		}))
		defer mempoolSrv.Close()

		coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": -5, "message": "No such mempool or blockchain transaction"},
			})
		}))
		defer coreSrv.Close()

		f := (&NetworkDataFetcher{client: mempoolSrv.Client(), baseURL: mempoolSrv.URL}).
			WithCoreRPC(NewCoreRPCClient(coreSrv.URL, "user", "pass"))
		proof, err := f.ProveFunding(context.Background(), upperHash, a.EncodeAddress(), 2500, 2)
		if err != nil {
			t.Fatalf("ProveFunding fallback: %v", err)
		}
		if proof.TxID != tx.TxHash().String() || proof.Confirmations != 2 {
			t.Fatalf("proof = %+v", proof)
		}
	})
}

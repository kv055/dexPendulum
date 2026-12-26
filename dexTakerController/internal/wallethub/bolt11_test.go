package lnd

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
)

func TestDecodeBOLT11LocalMainnetAndRejectsInvalid(t *testing.T) {
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	payHash := sha256.Sum256([]byte("test-preimage-bolt11"))
	ts := time.Unix(1750000000, 0)
	inv, err := zpay32.NewInvoice(
		&chaincfg.MainNetParams,
		payHash,
		ts,
		zpay32.Amount(lnwire.MilliSatoshi(125000)),
		zpay32.Expiry(10*time.Minute),
		zpay32.Description("test"),
	)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := inv.Encode(zpay32.MessageSigner{
		SignCompact: func(msg []byte) ([]byte, error) {
			digest := sha256.Sum256(msg)
			return ecdsa.SignCompact(priv, digest[:], true), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := DecodeBOLT11(encoded)
	if err != nil {
		t.Fatalf("DecodeBOLT11: %v", err)
	}
	wantDest := hex.EncodeToString(priv.PubKey().SerializeCompressed())
	if got.Destination != wantDest || got.PaymentHash != hex.EncodeToString(payHash[:]) {
		t.Fatalf("dest/hash = %+v, want %s / %x", got, wantDest, payHash)
	}
	if got.NumMSatoshis != "125000" || got.NumSatoshis != "125" || got.Timestamp != "1750000000" || got.Expiry != "600" {
		t.Fatalf("fields = %+v", got)
	}
	if _, err := DecodeBOLT11("lnbc1000n1notavalidinvoice"); err == nil {
		t.Fatal("expected invalid BOLT11 to fail")
	}
}

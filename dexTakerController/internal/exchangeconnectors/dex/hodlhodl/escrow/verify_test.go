package escrow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// The constants below are the examples in https://hodlhodl.com/api/docs, read on
// 2026-12-30.
const (
	docsEncryptedSeed = "ES1:7eda9c6f743602a3175d4c522381ab8fb402a75e57cdb3af38aaa0511eac09f28ac45e6f3c368962453de190081f94311fbeab69406e8a36241f0f79bb5d81ee881c73eea3cc488f501cf0030355374f1bba0c16071a773e9e7c1879:8a4acbac1c107faf5652782d5b569a7e:pbkdf2:10000"
	docsPassword      = "gg5GvNZAwgWQeVS" // gitleaks:allow -- public example from the API docs
	docsSeed          = "646131227d65c6d729bc82ddc9e4d141ab69b1ee0dc840cf07183fc8b6f7faeb9ba2d9f0ad357102c578a74700c4491349cd4002991a1c4e8d41accc538d27cc"
	// The docs give 4aca31a8e38da930d260253b8c02191abf4bf40bce355712522ac369229b7ea5 for
	// index 10164. That key does not follow from docsSeed on m/10164 or on any other common
	// path, although docsXPub does. This is the standard BIP32 key for m/10164, computed
	// with an independent implementation.
	standardKey10164 = "f484de1fb7883f8a35c794e32b4f9c286caf1cf50272a4991917eb9ed06f29fb" // gitleaks:allow -- derived from the public example seed

	docsXPub = "xpub661MyMwAqRbcFRUMeZHWy6W9D7MkVbboYehf3RrDPdGFxqfHD3uWBJfMFrrMjTNEddTgYSFktearKrCnoAZV949SSNpakwMGPDeu98DZFiU"

	docsPresignedRelease = "01000000000101931f8e609e3e5a15d6c4965f5cbbb29c32a6f2e9e49e5f0194fc41cf8fdd441c0000000023220020cd95d131bdda6c0a2b061f304f369d5fdbedb222251e9e65194c02b6cddb695fffffffff021a5b9041000000001976a914f78cccb98956d9412ec023e18329d98e134c3fa888ac584d0000000000001600149c8653aa0f661dec64a4cd2dc7f7a817a69cfa270400473044022068b0fa4ecd1760821d2b10686d60b42d53424d4d548f8aa1131b97f357c1b9750220720b333d173d59c28ceea65aab4db87674dfbfe9d09b23dfc2dd8412068264d701460000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000069522103e27f9040e7fc6fde805fb85dee6f1702c78e68893d3c1122139806c9e78cdc9c2102b87111f1d810619104a3e39804de7e78f78e0b803c0f3f4ac53ced0db612c69b2102146c3eccb0e066935cdaa763700e24c038f552f365eff35516a2aac48759c25653ae00000000"
	docsInAmount         = 1100000000
	docsGoesToBuyer      = 1099979546
)

func TestDocsSeedAndKeyVectors(t *testing.T) {
	seed, err := DecryptSeed(docsEncryptedSeed, docsPassword)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(seed); got != docsSeed {
		t.Fatalf("seed = %s, want %s", got, docsSeed)
	}
	master, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	if xpub, err := master.Neuter(); err != nil || xpub.String() != docsXPub {
		t.Fatalf("xpub = %v (%v), want %s", xpub, err, docsXPub)
	}
	key, err := DeriveKey(seed, 10164)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(key.Serialize()); got != standardKey10164 {
		t.Fatalf("m/10164 = %s, want %s", got, standardKey10164)
	}
	if _, err := DecryptSeed(docsEncryptedSeed, "wrong"); err == nil {
		t.Fatal("accepted a wrong payment password")
	}
}

// TestDocsPresignedReleaseLayout reads the documented transaction the way
// SignRelease does. HodlHodl's own signature only verifies if the sighash type,
// the satoshi unit of in_amounts and the script code are all right.
func TestDocsPresignedReleaseLayout(t *testing.T) {
	tx, err := decodeTx(docsPresignedRelease)
	if err != nil {
		t.Fatal(err)
	}
	witness := tx.TxIn[0].Witness
	script := witness[len(witness)-1]
	pubKeys, err := parseMultisigPubKeys(script)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := sighashSegwit(tx, 0, script, docsInAmount)
	if err != nil {
		t.Fatal(err)
	}
	server, err := ecdsa.ParseDERSignature(witness[1][:len(witness[1])-1])
	if err != nil || !server.Verify(digest, pubKeys[0]) {
		t.Fatalf("HodlHodl's signature does not verify over our sighash: %v", err)
	}
	ours := bytes.Repeat([]byte{7}, 71)
	got := assembleMultisigWitness(witness, ours, 1, digest, pubKeys, script)
	if len(got) != 4 || len(got[0]) != 0 || !bytes.Equal(got[1], witness[1]) || !bytes.Equal(got[2], ours) || !bytes.Equal(got[3], script) {
		t.Fatalf("witness = %x, want [empty, server, ours, script]", got)
	}
	if tx.TxOut[0].Value != docsGoesToBuyer {
		t.Fatalf("buyer output = %d", tx.TxOut[0].Value)
	}
	program := sha256.Sum256(script)
	if want := append([]byte{34, 0, 32}, program[:]...); !bytes.Equal(tx.TxIn[0].SignatureScript, want) {
		t.Fatalf("redeem script = %x, want %x", tx.TxIn[0].SignatureScript, want)
	}
}

// testRelease is a funded escrow with HodlHodl's presigned release for it.
type testRelease struct {
	seller  *btcec.PrivateKey
	script  []byte
	address string
	funding *wire.MsgTx
	tx      *wire.MsgTx
	terms   ReleaseTerms
}

func escrowFor(t *testing.T, keys ...*btcec.PrivateKey) (script []byte, address string, program []byte) {
	t.Helper()
	builder := txscript.NewScriptBuilder().AddOp(txscript.OP_2)
	for _, key := range keys {
		builder.AddData(key.PubKey().SerializeCompressed())
	}
	script, err := builder.AddInt64(int64(len(keys))).AddOp(txscript.OP_CHECKMULTISIG).Script()
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(script)
	program = append([]byte{0, 32}, hash[:]...)
	addr, err := btcutil.NewAddressScriptHash(program, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	return script, addr.EncodeAddress(), program
}

func newTestRelease(t *testing.T) *testRelease {
	t.Helper()
	server, seller, buyer := testKey(t, "server", 1), testKey(t, "seller", 2), testKey(t, "buyer", 3)
	script, address, program := escrowFor(t, server, seller, buyer)
	addr, _ := btcutil.DecodeAddress(address, &chaincfg.MainNetParams)
	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatal(err)
	}
	funding := wire.NewMsgTx(2)
	funding.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	funding.AddTxOut(wire.NewTxOut(5_000, []byte{txscript.OP_TRUE})) // change
	funding.AddTxOut(wire.NewTxOut(100_000, pkScript))
	hash := funding.TxHash()
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&hash, 1), append([]byte{34}, program...), nil))
	tx.AddTxOut(wire.NewTxOut(98_000, []byte{txscript.OP_TRUE}))
	tx.AddTxOut(wire.NewTxOut(1_200, []byte{txscript.OP_TRUE}))
	digest, err := sighashSegwit(tx, 0, script, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	tx.TxIn[0].Witness = wire.TxWitness{{}, append(ecdsa.Sign(server, digest).Serialize(), byte(txscript.SigHashAll)), make([]byte, 70), script}
	return &testRelease{seller: seller, script: script, address: address, funding: funding, tx: tx,
		terms: ReleaseTerms{EscrowAddress: address, InAmounts: []int64{100_000}, GoesToBuyer: 98_000}}
}

func testKey(t *testing.T, name string, index uint32) *btcec.PrivateKey {
	t.Helper()
	key, err := DeriveKey([]byte(strings.Repeat(name+"-seed-", 4)), index)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func txHex(t *testing.T, tx *wire.MsgTx) string {
	t.Helper()
	raw, err := serializeTx(tx)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw)
}

func (r *testRelease) verify(t *testing.T) error {
	t.Helper()
	return VerifyRelease(txHex(t, r.tx), r.script, r.terms, map[string]string{r.tx.TxIn[0].PreviousOutPoint.Hash.String(): txHex(t, r.funding)})
}

// TestVerifiedReleaseIsSpendable signs a verified release and runs it through
// the consensus script engine.
func TestVerifiedReleaseIsSpendable(t *testing.T) {
	r := newTestRelease(t)
	if err := r.verify(t); err != nil {
		t.Fatal(err)
	}
	signed, err := SignRelease(txHex(t, r.tx), r.terms.InAmounts, r.script, r.seller)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := decodeTx(signed)
	if err != nil {
		t.Fatal(err)
	}
	out := r.funding.TxOut[1]
	fetcher := txscript.NewCannedPrevOutputFetcher(out.PkScript, out.Value)
	engine, err := txscript.NewEngine(out.PkScript, tx, 0, txscript.StandardVerifyFlags, nil, txscript.NewTxSigHashes(tx, fetcher), out.Value, fetcher)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Execute(); err != nil {
		t.Fatalf("signed release is not spendable: %v", err)
	}
}

func TestVerifyReleaseRefusesMismatches(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *testRelease)
		want   string
	}{
		"another trade's escrow": {func(t *testing.T, r *testRelease) {
			_, r.terms.EscrowAddress, _ = escrowFor(t, testKey(t, "server", 1), testKey(t, "seller", 9), testKey(t, "buyer", 3))
		}, "does not belong"},
		"no recorded escrow": {func(_ *testing.T, r *testRelease) { r.terms.EscrowAddress = "" }, "does not belong"},
		"input is not the escrow": {func(_ *testing.T, r *testRelease) {
			r.tx.TxIn[0].PreviousOutPoint.Index = 0
			r.terms.InAmounts[0] = 5_000
		}, "does not spend from"},
		"input does not exist": {func(_ *testing.T, r *testRelease) { r.tx.TxIn[0].PreviousOutPoint.Index = 7 }, "does not exist"},
		"misreported amount":   {func(_ *testing.T, r *testRelease) { r.terms.InAmounts[0] = 99_000 }, "on-chain"},
		"missing amount":       {func(_ *testing.T, r *testRelease) { r.terms.InAmounts = nil }, "input amounts"},
		"other redeem script":  {func(_ *testing.T, r *testRelease) { r.tx.TxIn[0].SignatureScript = nil }, "redeem"},
		"same input twice": {func(_ *testing.T, r *testRelease) {
			r.tx.AddTxIn(r.tx.TxIn[0])
			r.terms.InAmounts = []int64{100_000, 100_000}
		}, "twice"},
		"buyer output missing":  {func(_ *testing.T, r *testRelease) { r.terms.GoesToBuyer = 98_001 }, "no output pays"},
		"no buyer payout":       {func(_ *testing.T, r *testRelease) { r.terms.GoesToBuyer = 0 }, "no output pays"},
		"most goes elsewhere":   {func(_ *testing.T, r *testRelease) { r.tx.TxOut[0].Value, r.terms.GoesToBuyer = 40_000, 40_000 }, "only 40000"},
		"more out than in":      {func(_ *testing.T, r *testRelease) { r.tx.TxOut[1].Value = 3_000 }, "exceed"},
		"negative output":       {func(_ *testing.T, r *testRelease) { r.tx.TxOut[1].Value = -1 }, "invalid amount"},
		"forged funding answer": {func(_ *testing.T, r *testRelease) { r.funding.TxOut[1].Value = 1 }, "another id"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRelease(t)
			tc.change(t, r)
			if err := r.verify(t); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestVerifyAddress(t *testing.T) {
	r := newTestRelease(t)
	if err := VerifyAddress(r.address, r.script, r.seller); err != nil {
		t.Fatal(err)
	}
	if err := VerifyAddress(r.address, r.script, testKey(t, "stranger", 1)); err == nil {
		t.Fatal("accepted an escrow without our key")
	}
	if err := VerifyAddress("3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy", r.script, r.seller); err == nil {
		t.Fatal("accepted an address that is not the escrow's")
	}
	twoOfTwo, address, _ := escrowFor(t, r.seller, testKey(t, "server", 1))
	if err := VerifyAddress(address, twoOfTwo, r.seller); err == nil {
		t.Fatal("accepted a 2-of-2 escrow")
	}
	if err := VerifyAddress(r.address, nil, r.seller); err == nil {
		t.Fatal("accepted an empty script")
	}
}

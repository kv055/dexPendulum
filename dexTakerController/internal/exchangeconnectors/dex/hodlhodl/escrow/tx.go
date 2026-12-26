package escrow

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// parseTx decodes a raw Bitcoin transaction (legacy or segwit serialization)
// using btcd/wire and rejects trailing garbage bytes.
func parseTx(raw []byte) (*wire.MsgTx, error) {
	tx := wire.NewMsgTx(wire.TxVersion)
	r := bytes.NewReader(raw)
	if err := tx.Deserialize(r); err != nil {
		return nil, fmt.Errorf("deserialize tx: %w", err)
	}
	if r.Len() != 0 {
		return nil, fmt.Errorf("deserialize tx: %d trailing byte(s)", r.Len())
	}
	return tx, nil
}

// serializeTx encodes tx using btcd/wire (segwit when any input carries
// witness data, legacy otherwise).
func serializeTx(tx *wire.MsgTx) ([]byte, error) {
	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		return nil, fmt.Errorf("serialize tx: %w", err)
	}
	return buf.Bytes(), nil
}

// sighashSegwit computes the BIP-143 (SegWit v0) SIGHASH_ALL digest for input
// idx using btcd/txscript.
func sighashSegwit(tx *wire.MsgTx, idx int, scriptCode []byte, amount int64) ([]byte, error) {
	if idx < 0 || idx >= len(tx.TxIn) {
		return nil, fmt.Errorf("input index %d out of range", idx)
	}
	fetcher := txscript.NewCannedPrevOutputFetcher(scriptCode, amount)
	sigHashes := txscript.NewTxSigHashes(tx, fetcher)
	return txscript.CalcWitnessSigHash(scriptCode, sigHashes, txscript.SigHashAll, tx, idx, amount)
}

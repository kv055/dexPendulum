package escrow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// VerifyAddress checks that address is the escrow HodlHodl specifies: a 2-of-3
// P2SH(P2WSH) multisig over witnessScript in which key is one of the three. BTC
// sent to any other address could not be released or refunded with our key.
func VerifyAddress(address string, witnessScript []byte, key *btcec.PrivateKey) error {
	if key == nil {
		return errors.New("escrow: nil signing key")
	}
	if _, err := verifyScript(address, witnessScript); err != nil {
		return err
	}
	pubKeys, err := parseMultisigPubKeys(witnessScript)
	if err != nil {
		return err
	}
	for _, pk := range pubKeys {
		if pk.IsEqual(key.PubKey()) {
			return nil
		}
	}
	return errors.New("escrow: our key is not part of the escrow script")
}

// verifyScript returns the P2WSH program of witnessScript once it is a 2-of-3
// multisig that hashes to address.
func verifyScript(address string, witnessScript []byte) ([]byte, error) {
	keys, signatures, err := txscript.CalcMultiSigStats(witnessScript)
	if err != nil {
		return nil, fmt.Errorf("escrow: witness script is not a multisig: %w", err)
	}
	if keys != 3 || signatures != 2 {
		return nil, fmt.Errorf("escrow: witness script is %d-of-%d, want 2-of-3", signatures, keys)
	}
	scriptHash := sha256.Sum256(witnessScript)
	program := append([]byte{txscript.OP_0, txscript.OP_DATA_32}, scriptHash[:]...)
	expected, err := btcutil.NewAddressScriptHash(program, &chaincfg.MainNetParams)
	if err != nil {
		return nil, fmt.Errorf("escrow: derive address: %w", err)
	}
	if address = strings.TrimSpace(address); address != expected.EncodeAddress() {
		return nil, fmt.Errorf("escrow: address %q does not belong to the escrow script (want %s)", address, expected.EncodeAddress())
	}
	return program, nil
}

// ReleaseTerms is what a release transaction must match before it is signed.
type ReleaseTerms struct {
	// EscrowAddress is where this trade's BTC was sent. Take it from our own
	// record of the trade, never from the answer that carries the transaction.
	EscrowAddress string
	// InAmounts is the reported satoshi amount of each input, in input order.
	InAmounts []int64
	// GoesToBuyer is the reported satoshi payout to the buyer.
	GoesToBuyer int64
}

// InputTxIDs returns the ids of the transactions that an unsigned release
// spends from, so that the caller can load them for VerifyRelease.
func InputTxIDs(unsignedHex string) ([]string, error) {
	tx, err := decodeTx(unsignedHex)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(tx.TxIn))
	var ids []string
	for _, in := range tx.TxIn {
		if id := in.PreviousOutPoint.Hash.String(); !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// VerifyRelease checks an unsigned release against the trade before it is
// signed. Every input must spend an output that pays the trade's escrow with
// the reported amount, as shown by fundingTxs (raw hex by transaction id). The
// outputs must contain the reported buyer payout, that payout must be most of
// the escrow, and they may not exceed what goes in.
//
// HodlHodl does not show a seller the buyer's address, so this cannot confirm
// who receives the payout.
func VerifyRelease(unsignedHex string, witnessScript []byte, terms ReleaseTerms, fundingTxs map[string]string) error {
	program, err := verifyScript(terms.EscrowAddress, witnessScript)
	if err != nil {
		return err
	}
	tx, err := decodeTx(unsignedHex)
	if err != nil {
		return err
	}
	if len(tx.TxIn) == 0 || len(terms.InAmounts) != len(tx.TxIn) {
		return fmt.Errorf("escrow: have %d input amounts but tx has %d inputs", len(terms.InAmounts), len(tx.TxIn))
	}
	escrowAddress, err := btcutil.NewAddressScriptHash(program, &chaincfg.MainNetParams)
	if err != nil {
		return fmt.Errorf("escrow: derive address: %w", err)
	}
	escrowScript, err := txscript.PayToAddrScript(escrowAddress)
	if err != nil {
		return fmt.Errorf("escrow: derive output script: %w", err)
	}
	redeemPush, err := txscript.NewScriptBuilder().AddData(program).Script()
	if err != nil {
		return fmt.Errorf("escrow: build redeem script: %w", err)
	}

	var totalIn int64
	spent := make(map[wire.OutPoint]bool, len(tx.TxIn))
	for i, in := range tx.TxIn {
		if spent[in.PreviousOutPoint] {
			return fmt.Errorf("escrow: input %d spends the same output twice", i)
		}
		spent[in.PreviousOutPoint] = true
		if !bytes.Equal(in.SignatureScript, redeemPush) {
			return fmt.Errorf("escrow: input %d does not redeem the escrow script", i)
		}
		id := in.PreviousOutPoint.Hash.String()
		funding, err := decodeTx(fundingTxs[id])
		if err != nil {
			return fmt.Errorf("escrow: funding transaction %s: %w", id, err)
		}
		if funding.TxHash() != in.PreviousOutPoint.Hash {
			return fmt.Errorf("escrow: funding transaction %s has another id", id)
		}
		if int64(in.PreviousOutPoint.Index) >= int64(len(funding.TxOut)) {
			return fmt.Errorf("escrow: input %d spends an output that does not exist", i)
		}
		out := funding.TxOut[in.PreviousOutPoint.Index]
		if !bytes.Equal(out.PkScript, escrowScript) {
			return fmt.Errorf("escrow: input %d does not spend from the trade's escrow %s", i, terms.EscrowAddress)
		}
		if out.Value != terms.InAmounts[i] {
			return fmt.Errorf("escrow: input %d holds %d sats on-chain, reported as %d", i, out.Value, terms.InAmounts[i])
		}
		totalIn += out.Value
	}

	var totalOut int64
	paysBuyer := false
	for i, out := range tx.TxOut {
		if out.Value < 0 || out.Value > btcutil.MaxSatoshi {
			return fmt.Errorf("escrow: output %d has invalid amount %d", i, out.Value)
		}
		totalOut += out.Value
		paysBuyer = paysBuyer || out.Value == terms.GoesToBuyer
	}
	if terms.GoesToBuyer <= 0 || !paysBuyer {
		return fmt.Errorf("escrow: no output pays the reported %d sats to the buyer", terms.GoesToBuyer)
	}
	if totalOut > totalIn {
		return fmt.Errorf("escrow: outputs of %d sats exceed the %d sats in escrow", totalOut, totalIn)
	}
	if terms.GoesToBuyer <= totalIn/2 {
		return fmt.Errorf("escrow: buyer would get only %d of %d sats", terms.GoesToBuyer, totalIn)
	}
	return nil
}

func decodeTx(rawHex string) (*wire.MsgTx, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(rawHex))
	if err != nil {
		return nil, fmt.Errorf("escrow: decode tx hex: %w", err)
	}
	tx, err := parseTx(raw)
	if err != nil {
		return nil, fmt.Errorf("escrow: parse tx: %w", err)
	}
	return tx, nil
}

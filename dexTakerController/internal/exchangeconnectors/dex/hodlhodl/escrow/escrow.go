// Package escrow implements the local Bitcoin signing HodlHodl's non-custodial release
// requires: decrypt the account seed, derive the per-contract key, and sign the release
// transaction. It is isolated and unit-tested because it moves real BTC.
//
// IMPORTANT (pending live verification): three details cannot be pinned without a real
// HodlHodl contract and are implemented to the most standard interpretation, clearly
// marked: (1) the AES-GCM byte layout inside the `ES1:` seed blob, (2) that derivation is
// a single non-hardened BIP32 step m/<index> from the seed master, and (3) the position of
// our signature within each input's P2WSH multisig witness stack. Validate all three
// against a live release_transaction before mainnet use.
package escrow

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"golang.org/x/crypto/pbkdf2"
)

const (
	// aes128KeyLen is the PBKDF2 output length for AES-128.
	aes128KeyLen = 16
	// gcmNonceLen is the standard AES-GCM nonce length; assumed prepended to the
	// ciphertext in the ES1 blob.
	gcmNonceLen = 12
)

// DecryptSeed decrypts a HodlHodl `ES1:<ciphertext_hex>:<salt_hex>:pbkdf2:<iters>` seed
// blob with the account payment password. The PBKDF2-HMAC-SHA256 output (16 bytes) is the
// AES-128-GCM key; the ciphertext is assumed to be nonce(12) || ciphertext || tag.
func DecryptSeed(encryptedSeed, paymentPassword string) ([]byte, error) {
	parts := strings.Split(strings.TrimSpace(encryptedSeed), ":")
	if len(parts) != 5 || parts[0] != "ES1" || parts[3] != "pbkdf2" {
		return nil, fmt.Errorf("escrow: unrecognized encrypted seed format (want ES1:<ct>:<salt>:pbkdf2:<iters>)")
	}
	ciphertext, err := hex.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("escrow: decode ciphertext: %w", err)
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("escrow: decode salt: %w", err)
	}
	iters, err := strconv.Atoi(parts[4])
	if err != nil || iters <= 0 {
		return nil, fmt.Errorf("escrow: invalid pbkdf2 iteration count %q", parts[4])
	}

	key := pbkdf2.Key([]byte(paymentPassword), salt, iters, aes128KeyLen, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("escrow: aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("escrow: aes-gcm: %w", err)
	}
	if len(ciphertext) < gcmNonceLen+gcm.Overhead() {
		return nil, errors.New("escrow: ciphertext too short for nonce+tag")
	}
	nonce, ct := ciphertext[:gcmNonceLen], ciphertext[gcmNonceLen:]
	seed, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("escrow: seed decrypt failed (wrong payment password or layout?): %w", err)
	}
	return seed, nil
}

// DeriveKey derives the per-contract escrow private key at BIP32 path m/<index>
// (a single non-hardened step) from the decrypted seed using btcd's hdkeychain.
func DeriveKey(seed []byte, index uint32) (*btcec.PrivateKey, error) {
	if len(seed) == 0 {
		return nil, errors.New("escrow: empty seed")
	}
	if index >= hdkeychain.HardenedKeyStart {
		return nil, fmt.Errorf("escrow: index %d is hardened; only non-hardened derivation is supported", index)
	}
	master, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		return nil, fmt.Errorf("escrow: derive BIP32 master: %w", err)
	}
	child, err := master.Derive(index)
	if err != nil {
		return nil, fmt.Errorf("escrow: derive BIP32 child m/%d: %w", index, err)
	}
	priv, err := child.ECPrivKey()
	if err != nil {
		return nil, fmt.Errorf("escrow: extract derived private key: %w", err)
	}
	return priv, nil
}

// SignRelease signs every input of the unsigned release transaction with key, treating each
// input as a P2WSH multisig over witnessScript with the corresponding satoshi amount from
// inAmounts (input order). It returns the segwit-serialized signed transaction hex.
func SignRelease(unsignedHex string, inAmounts []int64, witnessScript []byte, key *btcec.PrivateKey) (string, error) {
	if key == nil {
		return "", errors.New("escrow: nil signing key")
	}
	if len(witnessScript) == 0 {
		return "", errors.New("escrow: empty witness script")
	}
	raw, err := hex.DecodeString(strings.TrimSpace(unsignedHex))
	if err != nil {
		return "", fmt.Errorf("escrow: decode tx hex: %w", err)
	}
	tx, err := parseTx(raw)
	if err != nil {
		return "", fmt.Errorf("escrow: parse tx: %w", err)
	}
	if len(inAmounts) != len(tx.TxIn) {
		return "", fmt.Errorf("escrow: have %d input amounts but tx has %d inputs", len(inAmounts), len(tx.TxIn))
	}

	pubKeys, err := parseMultisigPubKeys(witnessScript)
	if err != nil {
		return "", err
	}
	ownPub := key.PubKey().SerializeCompressed()
	ownIdx := -1
	for idx, pk := range pubKeys {
		if bytes.Equal(pk.SerializeCompressed(), ownPub) {
			ownIdx = idx
			break
		}
	}
	if ownIdx < 0 {
		return "", errors.New("escrow: derived signing key is not present in witnessScript")
	}

	for i := range tx.TxIn {
		sighash, err := sighashSegwit(tx, i, witnessScript, inAmounts[i])
		if err != nil {
			return "", fmt.Errorf("escrow: sighash input %d: %w", i, err)
		}
		sig := ecdsa.Sign(key, sighash)
		sigWithType := append(sig.Serialize(), byte(txscript.SigHashAll))
		tx.TxIn[i].Witness = wire.TxWitness(assembleMultisigWitness(tx.TxIn[i].Witness, sigWithType, ownIdx, sighash, pubKeys, witnessScript))
	}
	encoded, err := serializeTx(tx)
	if err != nil {
		return "", fmt.Errorf("escrow: serialize signed tx: %w", err)
	}
	return hex.EncodeToString(encoded), nil
}

// parseMultisigPubKeys parses standard bare P2WSH multisig scripts of the form:
// OP_M <pubkey 1> ... <pubkey N> OP_N OP_CHECKMULTISIG using btcd/txscript's tokenizer.
func parseMultisigPubKeys(script []byte) ([]*btcec.PublicKey, error) {
	tokenizer := txscript.MakeScriptTokenizer(0, script)
	if !tokenizer.Next() || !txscript.IsSmallInt(tokenizer.Opcode()) {
		return nil, errors.New("escrow: witnessScript missing valid M threshold")
	}
	m := txscript.AsSmallInt(tokenizer.Opcode())
	if m < 1 || m > 16 {
		return nil, errors.New("escrow: invalid M-of-N threshold in witnessScript")
	}

	var keys []*btcec.PublicKey
	var n int
	foundN := false
	for tokenizer.Next() {
		op := tokenizer.Opcode()
		data := tokenizer.Data()
		if len(data) > 0 {
			if len(data) != 33 && len(data) != 65 {
				return nil, errors.New("escrow: malformed pubkey push in witnessScript")
			}
			pk, err := btcec.ParsePubKey(data)
			if err != nil {
				return nil, fmt.Errorf("escrow: parse pubkey in witnessScript: %w", err)
			}
			keys = append(keys, pk)
			continue
		}
		if txscript.IsSmallInt(op) {
			n = txscript.AsSmallInt(op)
			foundN = true
			break
		}
		return nil, errors.New("escrow: unexpected opcode in witnessScript")
	}
	if err := tokenizer.Err(); err != nil {
		return nil, fmt.Errorf("escrow: tokenize witnessScript: %w", err)
	}
	if !foundN || n < m || n > 16 {
		return nil, errors.New("escrow: invalid M-of-N threshold in witnessScript")
	}
	if !tokenizer.Next() || tokenizer.Opcode() != txscript.OP_CHECKMULTISIG || !tokenizer.Done() {
		return nil, errors.New("escrow: witnessScript is not a CHECKMULTISIG script")
	}
	if len(keys) != n {
		return nil, fmt.Errorf("escrow: witnessScript pubkey count %d does not match N=%d", len(keys), n)
	}
	return keys, nil
}

// assembleMultisigWitness builds a valid BIP141/CHECKMULTISIG witness stack:
// [OP_0 dummy, sigs in ascending witnessScript pubkey order..., witnessScript].
// Any empty placeholder slots from a server-presigned transaction are discarded,
// and existing signatures are matched to their pubkey so order always matches
// OP_CHECKMULTISIG regardless of whether our key precedes or follows the server's.
func assembleMultisigWitness(existing [][]byte, ourSig []byte, ownIdx int, sighash []byte, pubKeys []*btcec.PublicKey, witnessScript []byte) [][]byte {
	slots := make([][]byte, len(pubKeys))
	for idx, elem := range existing {
		if len(elem) == 0 {
			continue // drop OP_0 dummy and any empty placeholder slots
		}
		if idx == len(existing)-1 && bytes.Equal(elem, witnessScript) {
			continue // drop trailing witnessScript; re-appended at the end
		}
		if len(elem) < 9 {
			continue
		}
		der := elem[:len(elem)-1] // strip sighash byte
		parsed, err := ecdsa.ParseDERSignature(der)
		if err != nil {
			continue
		}
		for pkIdx, pk := range pubKeys {
			if slots[pkIdx] == nil && parsed.Verify(sighash, pk) {
				slots[pkIdx] = elem
				break
			}
		}
	}
	// If our key already occupies ownIdx (e.g. duplicate pubkeys in tests), place
	// our signature in the first free matching slot; otherwise overwrite ownIdx.
	if slots[ownIdx] == nil {
		slots[ownIdx] = ourSig
	} else {
		ownBytes := pubKeys[ownIdx].SerializeCompressed()
		placed := false
		for pkIdx, pk := range pubKeys {
			if slots[pkIdx] == nil && bytes.Equal(pk.SerializeCompressed(), ownBytes) {
				slots[pkIdx] = ourSig
				placed = true
				break
			}
		}
		if !placed {
			slots[ownIdx] = ourSig
		}
	}
	out := make([][]byte, 0, len(pubKeys)+2)
	out = append(out, []byte{}) // OP_0 CHECKMULTISIG dummy
	for _, s := range slots {
		if len(s) > 0 {
			out = append(out, s)
		}
	}
	out = append(out, witnessScript)
	return out
}

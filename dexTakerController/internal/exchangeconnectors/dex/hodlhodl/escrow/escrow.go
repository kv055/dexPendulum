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
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	secp256k1 "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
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

// DeriveKey derives the per-contract escrow private key at BIP32 path m/<index> (a single
// non-hardened step) from the decrypted seed.
func DeriveKey(seed []byte, index uint32) (*secp256k1.PrivateKey, error) {
	if len(seed) == 0 {
		return nil, errors.New("escrow: empty seed")
	}
	if index >= 0x80000000 {
		return nil, fmt.Errorf("escrow: index %d is hardened; only non-hardened derivation is supported", index)
	}

	// BIP32 master from seed.
	h := hmac.New(sha512.New, []byte("Bitcoin seed"))
	_, _ = h.Write(seed)
	I := h.Sum(nil)
	var master secp256k1.ModNScalar
	if master.SetByteSlice(I[:32]) {
		return nil, errors.New("escrow: master key >= curve order")
	}
	if master.IsZero() {
		return nil, errors.New("escrow: master key is zero")
	}
	chainCode := I[32:]

	// Single non-hardened child m/index.
	parentPriv := secp256k1.NewPrivateKey(&master)
	var data []byte
	data = append(data, parentPriv.PubKey().SerializeCompressed()...)
	var idx [4]byte
	binary.BigEndian.PutUint32(idx[:], index)
	data = append(data, idx[:]...)

	ch := hmac.New(sha512.New, chainCode)
	_, _ = ch.Write(data)
	ci := ch.Sum(nil)
	var childScalar secp256k1.ModNScalar
	if childScalar.SetByteSlice(ci[:32]) {
		return nil, errors.New("escrow: derived IL >= curve order")
	}
	childScalar.Add(&master) // child = IL + parent (mod n)
	if childScalar.IsZero() {
		return nil, errors.New("escrow: derived child key is zero")
	}
	return secp256k1.NewPrivateKey(&childScalar), nil
}

// SignRelease signs every input of the unsigned release transaction with key, treating each
// input as a P2WSH multisig over witnessScript with the corresponding satoshi amount from
// inAmounts (input order). It returns the segwit-serialized signed transaction hex.
//
// Witness assembly (see package note): our signature is inserted immediately before the
// trailing witnessScript element, after any signature(s) the HodlHodl server pre-placed.
// This ordering must be confirmed against a live contract — CHECKMULTISIG requires the
// signatures to follow the script's pubkey order.
func SignRelease(unsignedHex string, inAmounts []int64, witnessScript []byte, key *secp256k1.PrivateKey) (string, error) {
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
	if len(inAmounts) != len(tx.Inputs) {
		return "", fmt.Errorf("escrow: have %d input amounts but tx has %d inputs", len(inAmounts), len(tx.Inputs))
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

	for i := range tx.Inputs {
		sighash := tx.sighashSegwit(i, witnessScript, inAmounts[i])
		sig := ecdsa.Sign(key, sighash)
		sigWithType := append(sig.Serialize(), byte(sighashAll))
		tx.Inputs[i].Witness = assembleMultisigWitness(tx.Inputs[i].Witness, sigWithType, ownIdx, sighash, pubKeys, witnessScript)
	}
	tx.HasWitness = true
	return hex.EncodeToString(tx.serialize()), nil
}

// parseMultisigPubKeys parses standard bare P2WSH multisig scripts of the form:
// OP_M <33-byte pubkey 1> ... <33-byte pubkey N> OP_N OP_CHECKMULTISIG.
func parseMultisigPubKeys(script []byte) ([]*secp256k1.PublicKey, error) {
	if len(script) < 3 || script[len(script)-1] != 0xae { // OP_CHECKMULTISIG
		return nil, errors.New("escrow: witnessScript is not a CHECKMULTISIG script")
	}
	m := int(script[0]) - 0x50 // OP_1..OP_16 -> 1..16
	n := int(script[len(script)-2]) - 0x50
	if m < 1 || n < m || n > 16 {
		return nil, errors.New("escrow: invalid M-of-N threshold in witnessScript")
	}
	pos := 1
	end := len(script) - 2
	keys := make([]*secp256k1.PublicKey, 0, n)
	for pos < end {
		pushLen := int(script[pos])
		pos++
		if (pushLen != 33 && pushLen != 65) || pos+pushLen > end {
			return nil, errors.New("escrow: malformed pubkey push in witnessScript")
		}
		pk, err := secp256k1.ParsePubKey(script[pos : pos+pushLen])
		if err != nil {
			return nil, fmt.Errorf("escrow: parse pubkey in witnessScript: %w", err)
		}
		keys = append(keys, pk)
		pos += pushLen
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
func assembleMultisigWitness(existing [][]byte, ourSig []byte, ownIdx int, sighash []byte, pubKeys []*secp256k1.PublicKey, witnessScript []byte) [][]byte {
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

package peach

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// deterministicRand produces a reproducible cryptographically strong byte
// stream seeded by a 32-byte BIP32 key so an identity's OpenPGP keypair is
// recreated identically across restarts from the mnemonic alone.
type deterministicRand struct {
	seed    []byte
	counter uint64
	buf     []byte
}

func newDeterministicRand(seed []byte) *deterministicRand {
	s := make([]byte, len(seed))
	copy(s, seed)
	return &deterministicRand{seed: s}
}

func (d *deterministicRand) Read(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		if len(d.buf) == 0 {
			var ctr [8]byte
			binary.BigEndian.PutUint64(ctr[:], d.counter)
			d.counter++
			h := hmac.New(sha256.New, d.seed)
			_, _ = h.Write([]byte("peach-pgp-deterministic-v1:"))
			_, _ = h.Write(ctr[:])
			d.buf = h.Sum(nil)
		}
		n := copy(p[written:], d.buf)
		d.buf = d.buf[n:]
		written += n
	}
	return written, nil
}

// deriveDeterministicPGPEntity builds a deterministic Ed25519/Curve25519 OpenPGP
// keypair from the 32-byte key at m/5914'/<c>'/0'/0'. Using a fixed timestamp
// (Unix epoch 0, matching micro-key-producer) and deterministic RNG guarantees
// the armored public key and fingerprint are identical across restarts.
func deriveDeterministicPGPEntity(seed32 []byte) (*openpgp.Entity, error) {
	if len(seed32) < 32 {
		return nil, errors.New("pgp seed must be at least 32 bytes")
	}
	cfg := &packet.Config{
		Algorithm:              packet.PubKeyAlgoEdDSA,
		DefaultHash:            crypto.SHA256,
		DefaultCipher:          packet.CipherAES256,
		Time:                   func() time.Time { return time.Unix(0, 0).UTC() },
		Rand:                   newDeterministicRand(seed32),
		RSABits:                0,
		Curve:                  packet.Curve25519,
	}
	return openpgp.NewEntity("", "", "", cfg)
}

func parseArmoredPGPPrivateKey(armored, passphrase string) (*openpgp.Entity, error) {
	el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(armored))
	if err != nil {
		return nil, err
	}
	if len(el) == 0 {
		return nil, errors.New("no PGP keys found in armor")
	}
	entity := el[0]
	if entity.PrivateKey == nil {
		return nil, errors.New("PGP key does not contain a private key")
	}
	if entity.PrivateKey.Encrypted {
		if err := entity.PrivateKey.Decrypt([]byte(passphrase)); err != nil {
			return nil, fmt.Errorf("decrypt primary PGP key: %w", err)
		}
	}
	for i := range entity.Subkeys {
		if entity.Subkeys[i].PrivateKey != nil && entity.Subkeys[i].PrivateKey.Encrypted {
			if err := entity.Subkeys[i].PrivateKey.Decrypt([]byte(passphrase)); err != nil {
				return nil, fmt.Errorf("decrypt PGP subkey: %w", err)
			}
		}
	}
	return entity, nil
}

func armorPGPPublicKey(entity *openpgp.Entity) (string, error) {
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		return "", err
	}
	if err := entity.Serialize(w); err != nil {
		_ = w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// SignDetached produces an ASCII-armored detached PGP signature over plaintext.
func (id *Identity) SignDetached(plaintext string) (string, error) {
	var buf bytes.Buffer
	cfg := &packet.Config{DefaultHash: crypto.SHA256}
	if err := openpgp.ArmoredDetachSign(&buf, id.pgpEntity, strings.NewReader(plaintext), cfg); err != nil {
		return "", fmt.Errorf("peach: pgp sign: %w", err)
	}
	return buf.String(), nil
}

// VerifyDetached checks an armored detached PGP signature over plaintext
// against any of the supplied armored public keys.
func VerifyDetached(plaintext, armoredSig string, armoredPubKeys []string) bool {
	if strings.TrimSpace(armoredSig) == "" || len(armoredPubKeys) == 0 {
		return false
	}
	var keyring openpgp.EntityList
	for _, pub := range armoredPubKeys {
		el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(pub))
		if err != nil {
			continue
		}
		keyring = append(keyring, el...)
	}
	if len(keyring) == 0 {
		return false
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(keyring, strings.NewReader(plaintext), strings.NewReader(armoredSig), nil); err == nil {
		return true
	}
	return false
}

// SignAndEncrypt asymmetrically encrypts plaintext to all recipients and creates
// a detached PGP signature with our identity's PGP private key.
func (id *Identity) SignAndEncrypt(plaintext string, recipientArmoredPubKeys []string) (encrypted, signature string, err error) {
	var recipients openpgp.EntityList
	for _, pub := range recipientArmoredPubKeys {
		el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(pub))
		if err != nil {
			return "", "", fmt.Errorf("peach: parse recipient PGP key: %w", err)
		}
		recipients = append(recipients, el...)
	}
	if len(recipients) == 0 {
		return "", "", errors.New("peach: no recipient PGP keys provided")
	}

	var sigBuf bytes.Buffer
	cfg := &packet.Config{
		DefaultHash:   crypto.SHA256,
		DefaultCipher: packet.CipherAES256,
	}
	if err := openpgp.ArmoredDetachSign(&sigBuf, id.pgpEntity, strings.NewReader(plaintext), cfg); err != nil {
		return "", "", fmt.Errorf("peach: pgp detached sign: %w", err)
	}

	var encBuf bytes.Buffer
	aw, err := armor.Encode(&encBuf, "PGP MESSAGE", nil)
	if err != nil {
		return "", "", fmt.Errorf("peach: pgp armor: %w", err)
	}
	ew, err := openpgp.Encrypt(aw, recipients, nil, &openpgp.FileHints{IsBinary: true}, cfg)
	if err != nil {
		_ = aw.Close()
		return "", "", fmt.Errorf("peach: pgp encrypt: %w", err)
	}
	if _, err := io.WriteString(ew, plaintext); err != nil {
		_ = ew.Close()
		_ = aw.Close()
		return "", "", fmt.Errorf("peach: pgp write plaintext: %w", err)
	}
	if err := ew.Close(); err != nil {
		_ = aw.Close()
		return "", "", fmt.Errorf("peach: pgp close encrypt: %w", err)
	}
	if err := aw.Close(); err != nil {
		return "", "", fmt.Errorf("peach: pgp close armor: %w", err)
	}
	return encBuf.String(), sigBuf.String(), nil
}

// DecryptAsymmetric decrypts an armored PGP message addressed to our identity.
func (id *Identity) DecryptAsymmetric(armoredCiphertext string) (string, error) {
	block, err := armor.Decode(strings.NewReader(armoredCiphertext))
	if err != nil {
		return "", fmt.Errorf("peach: pgp decode armor: %w", err)
	}
	md, err := openpgp.ReadMessage(block.Body, openpgp.EntityList{id.pgpEntity}, nil, nil)
	if err != nil {
		return "", fmt.Errorf("peach: pgp decrypt: %w", err)
	}
	plain, err := io.ReadAll(md.UnverifiedBody)
	if err != nil {
		return "", fmt.Errorf("peach: pgp read plaintext: %w", err)
	}
	return string(plain), nil
}

// SignAndEncryptSymmetric encrypts plaintext with an OpenPGP symmetric AES-256
// message (matching Peach's OpenPGP.encryptSymmetric(..., { cipher: 2 })) and
// creates a detached signature with our identity's PGP key.
func (id *Identity) SignAndEncryptSymmetric(plaintext, passphrase string) (encrypted, signature string, err error) {
	cfg := &packet.Config{
		DefaultHash:   crypto.SHA256,
		DefaultCipher: packet.CipherAES256,
	}
	var sigBuf bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&sigBuf, id.pgpEntity, strings.NewReader(plaintext), cfg); err != nil {
		return "", "", fmt.Errorf("peach: pgp symmetric sign: %w", err)
	}

	var encBuf bytes.Buffer
	aw, err := armor.Encode(&encBuf, "PGP MESSAGE", nil)
	if err != nil {
		return "", "", fmt.Errorf("peach: pgp symmetric armor: %w", err)
	}
	ew, err := openpgp.SymmetricallyEncrypt(aw, []byte(passphrase), &openpgp.FileHints{IsBinary: true}, cfg)
	if err != nil {
		_ = aw.Close()
		return "", "", fmt.Errorf("peach: pgp symmetric encrypt: %w", err)
	}
	if _, err := io.WriteString(ew, plaintext); err != nil {
		_ = ew.Close()
		_ = aw.Close()
		return "", "", fmt.Errorf("peach: pgp symmetric write: %w", err)
	}
	if err := ew.Close(); err != nil {
		_ = aw.Close()
		return "", "", fmt.Errorf("peach: pgp symmetric close: %w", err)
	}
	if err := aw.Close(); err != nil {
		return "", "", fmt.Errorf("peach: pgp symmetric close armor: %w", err)
	}
	return encBuf.String(), sigBuf.String(), nil
}

// DecryptSymmetric decrypts an armored OpenPGP symmetric message with passphrase.
func DecryptSymmetric(armoredCiphertext, passphrase string) (string, error) {
	block, err := armor.Decode(strings.NewReader(armoredCiphertext))
	if err != nil {
		return "", fmt.Errorf("peach: pgp symmetric decode armor: %w", err)
	}
	tried := false
	md, err := openpgp.ReadMessage(block.Body, nil, func(keys []openpgp.Key, symmetric bool) ([]byte, error) {
		if tried {
			return nil, errors.New("wrong passphrase")
		}
		tried = true
		return []byte(passphrase), nil
	}, nil)
	if err != nil {
		return "", fmt.Errorf("peach: pgp symmetric decrypt: %w", err)
	}
	plain, err := io.ReadAll(md.UnverifiedBody)
	if err != nil {
		return "", fmt.Errorf("peach: pgp symmetric read: %w", err)
	}
	return string(plain), nil
}

// DecryptSymmetricKey decrypts contract.SymmetricKeyEncrypted and verifies its
// detached signature against the proven PGP keys of the participants.
func (id *Identity) DecryptSymmetricKey(encrypted, signature string, signerPubKeys []string) (string, error) {
	key, err := id.DecryptAsymmetric(encrypted)
	if err != nil {
		return "", err
	}
	if len(signerPubKeys) > 0 && !VerifyDetached(key, signature, signerPubKeys) {
		return "", errors.New("peach: symmetric key PGP signature verification failed")
	}
	return key, nil
}

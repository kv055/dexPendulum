package peach

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
)

const (
	nonceSealVersion = "v2"
	nonceSealDomain  = "peach/escrowV4/nonce/v2:"
	nonceSealIVBytes = 16
)

var (
	// ErrInvalidSealedNonce is returned when a sealed MuSig2 secret nonce fails
	// format, MAC, or PKCS#7 validation.
	ErrInvalidSealedNonce = errors.New("peach: INVALID_SEALED_NONCE")

	sealedNoncePattern = regexp.MustCompile(`^v2:([0-9a-f]{32}):((?:[0-9a-f]{32})+):([0-9a-f]{64})$`)
)

// NonceSealKeys derives the per-contract AES-256 encryption key and HMAC-SHA256
// authentication key from the identity's nonce-seal master private key
// (m/84'/<c>'/0'/55'/7'), matching peach-app's nonceSeal.ts byte-for-byte.
func (id *Identity) NonceSealKeys(contractID string) (encKey, macKey []byte, err error) {
	priv, err := id.NonceSealKey()
	if err != nil {
		return nil, nil, err
	}
	return deriveNonceSealKeys(priv.Serialize(), contractID), deriveNonceMACKey(priv.Serialize(), contractID), nil
}

func deriveNonceBaseKey(priv32 []byte, contractID string) []byte {
	h := hmac.New(sha256.New, priv32)
	_, _ = h.Write([]byte(nonceSealDomain + contractID))
	return h.Sum(nil)
}

func deriveNonceSealKeys(priv32 []byte, contractID string) []byte {
	k := deriveNonceBaseKey(priv32, contractID)
	h := hmac.New(sha256.New, k)
	_, _ = h.Write([]byte("enc"))
	return h.Sum(nil)
}

func deriveNonceMACKey(priv32 []byte, contractID string) []byte {
	k := deriveNonceBaseKey(priv32, contractID)
	h := hmac.New(sha256.New, k)
	_, _ = h.Write([]byte("mac"))
	return h.Sum(nil)
}

func nonceSealMAC(macKey []byte, ivHex, ctHex, contractID, publicNonceHex string) string {
	h := hmac.New(sha256.New, macKey)
	_, _ = h.Write([]byte(fmt.Sprintf("%s:%s:%s:%s:%s", nonceSealVersion, ivHex, ctHex, contractID, publicNonceHex)))
	return hex.EncodeToString(h.Sum(nil))
}

// SealSellerNonce encrypts a 97-byte MuSig2 secret nonce in Peach's v2 format:
//
//	v2:<iv_hex>:<aes256_cbc_pkcs7_ct_hex>:<hmac_sha256_hex>
//
// The MAC binds contractId and publicNonce so the server can neither read the
// nonce nor replay it on another contract or public nonce.
func (id *Identity) SealSellerNonce(contractID, publicNonceHex string, secretNonce []byte) (string, error) {
	if len(secretNonce) == 0 {
		return "", ErrInvalidSealedNonce
	}
	encKey, macKey, err := id.NonceSealKeys(contractID)
	if err != nil {
		return "", err
	}
	iv := make([]byte, nonceSealIVBytes)
	if _, err := rand.Read(iv); err != nil {
		return "", fmt.Errorf("peach: nonce seal iv: %w", err)
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	padded := pkcs7Pad(secretNonce, aes.BlockSize)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)

	ivHex := hex.EncodeToString(iv)
	ctHex := hex.EncodeToString(ct)
	macHex := nonceSealMAC(macKey, ivHex, ctHex, contractID, publicNonceHex)
	return fmt.Sprintf("%s:%s:%s:%s", nonceSealVersion, ivHex, ctHex, macHex), nil
}

// UnsealSellerNonce verifies the MAC in constant time and decrypts the sealed
// MuSig2 secret nonce for the exact (contractID, publicNonceHex) pair.
func (id *Identity) UnsealSellerNonce(contractID, publicNonceHex, sealed string) ([]byte, error) {
	m := sealedNoncePattern.FindStringSubmatch(sealed)
	if m == nil {
		return nil, ErrInvalidSealedNonce
	}
	ivHex, ctHex, macHex := m[1], m[2], m[3]
	encKey, macKey, err := id.NonceSealKeys(contractID)
	if err != nil {
		return nil, err
	}
	expectedMAC := nonceSealMAC(macKey, ivHex, ctHex, contractID, publicNonceHex)
	if subtle.ConstantTimeCompare([]byte(expectedMAC), []byte(macHex)) != 1 {
		return nil, ErrInvalidSealedNonce
	}
	iv, err := hex.DecodeString(ivHex)
	if err != nil || len(iv) != nonceSealIVBytes {
		return nil, ErrInvalidSealedNonce
	}
	ct, err := hex.DecodeString(ctHex)
	if err != nil || len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, ErrInvalidSealedNonce
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ct)
	unpadded, err := pkcs7Unpad(plain, aes.BlockSize)
	if err != nil {
		return nil, ErrInvalidSealedNonce
	}
	return unpadded, nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	out := make([]byte, len(data)+padLen)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(padLen)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, ErrInvalidSealedNonce
	}
	padLen := int(data[len(data)-1])
	if padLen <= 0 || padLen > blockSize || padLen > len(data) {
		return nil, ErrInvalidSealedNonce
	}
	for i := len(data) - padLen; i < len(data); i++ {
		if int(data[i]) != padLen {
			return nil, ErrInvalidSealedNonce
		}
	}
	return data[:len(data)-padLen], nil
}

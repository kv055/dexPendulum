package peach

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/tyler-smith/go-bip39"
)

// Network selects Bitcoin mainnet, testnet/signet, or regtest derivation and addresses.
type Network string

const (
	NetworkMainnet Network = "mainnet"
	NetworkTestnet Network = "testnet"
	NetworkRegtest Network = "regtest"
)

// ParseNetwork normalizes a network name (defaulting empty to mainnet).
func ParseNetwork(raw string) (Network, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "mainnet", "bitcoin", "main":
		return NetworkMainnet, nil
	case "testnet", "testnet3", "signet", "test":
		return NetworkTestnet, nil
	case "regtest":
		return NetworkRegtest, nil
	default:
		return "", fmt.Errorf("peach: unsupported network %q", raw)
	}
}

// ChainParams returns the btcd chain parameters for the network.
func (n Network) ChainParams() *chaincfg.Params {
	switch n {
	case NetworkTestnet:
		return &chaincfg.TestNet3Params
	case NetworkRegtest:
		return &chaincfg.RegressionNetParams
	default:
		return &chaincfg.MainNetParams
	}
}

// CoinType returns the BIP44/BIP48/BIP84 coin type (0 for mainnet, 1 otherwise).
func (n Network) CoinType() uint32 {
	if n == NetworkMainnet || n == "" {
		return 0
	}
	return 1
}

// Identity holds the deterministic BIP32 master wallet, Peach ID key
// (m/48'/<c>'/0'/0'), and OpenPGP keypair for a Peach account.
type Identity struct {
	network   Network
	root      *hdkeychain.ExtendedKey
	mainKey   *btcec.PrivateKey
	userID    string // compressed 33-byte pubkey hex of mainKey
	pgpEntity *openpgp.Entity
	pgpPubArm string
}

// IdentityOptions configures optional overrides when constructing an Identity.
type IdentityOptions struct {
	Network Network
	// Passphrase is an optional BIP39 passphrase (empty for standard Peach seeds).
	Passphrase string
	// ArmoredPGPPrivateKey optionally overrides the deterministic PGP keypair
	// (useful when importing a legacy non-deterministic Peach backup).
	ArmoredPGPPrivateKey string
	// PGPPassphrase unlocks ArmoredPGPPrivateKey when encrypted.
	PGPPassphrase string
}

// NewIdentityFromMnemonic derives a Peach Identity from a BIP39 mnemonic.
func NewIdentityFromMnemonic(mnemonic string, opts IdentityOptions) (*Identity, error) {
	mnemonic = strings.Join(strings.Fields(strings.TrimSpace(mnemonic)), " ")
	if mnemonic == "" {
		return nil, errors.New("peach: mnemonic is required")
	}
	if !bip39.IsMnemonicValid(mnemonic) {
		return nil, errors.New("peach: invalid BIP39 mnemonic")
	}
	seed := bip39.NewSeed(mnemonic, opts.Passphrase)
	return NewIdentityFromSeed(seed, opts)
}

// NewIdentityFromSeed derives a Peach Identity from a raw BIP32 seed.
func NewIdentityFromSeed(seed []byte, opts IdentityOptions) (*Identity, error) {
	if len(seed) < 16 {
		return nil, errors.New("peach: seed too short")
	}
	net := opts.Network
	if net == "" {
		net = NetworkMainnet
	}
	root, err := hdkeychain.NewMaster(seed, net.ChainParams())
	if err != nil {
		return nil, fmt.Errorf("peach: derive master key: %w", err)
	}
	mainExt, err := derivePath(root, []uint32{
		hardened(48), hardened(net.CoinType()), hardened(0), hardened(0),
	})
	if err != nil {
		return nil, fmt.Errorf("peach: derive main key: %w", err)
	}
	mainKey, err := mainExt.ECPrivKey()
	if err != nil {
		return nil, fmt.Errorf("peach: main privkey: %w", err)
	}

	var pgpEntity *openpgp.Entity
	if strings.TrimSpace(opts.ArmoredPGPPrivateKey) != "" {
		pgpEntity, err = parseArmoredPGPPrivateKey(opts.ArmoredPGPPrivateKey, opts.PGPPassphrase)
		if err != nil {
			return nil, fmt.Errorf("peach: parse armored pgp private key: %w", err)
		}
	} else {
		pgpExt, err := derivePath(root, []uint32{
			hardened(5914), hardened(net.CoinType()), hardened(0), hardened(0),
		})
		if err != nil {
			return nil, fmt.Errorf("peach: derive pgp seed key: %w", err)
		}
		pgpPriv, err := pgpExt.ECPrivKey()
		if err != nil {
			return nil, fmt.Errorf("peach: pgp seed privkey: %w", err)
		}
		pgpEntity, err = deriveDeterministicPGPEntity(pgpPriv.Serialize())
		if err != nil {
			return nil, fmt.Errorf("peach: derive deterministic pgp entity: %w", err)
		}
	}
	pgpPubArm, err := armorPGPPublicKey(pgpEntity)
	if err != nil {
		return nil, fmt.Errorf("peach: armor pgp public key: %w", err)
	}

	return &Identity{
		network:   net,
		root:      root,
		mainKey:   mainKey,
		userID:    hex.EncodeToString(mainKey.PubKey().SerializeCompressed()),
		pgpEntity: pgpEntity,
		pgpPubArm: pgpPubArm,
	}, nil
}

// Network returns the Bitcoin network this identity derives keys for.
func (id *Identity) Network() Network { return id.network }

// UserID returns the Peach user ID (33-byte compressed hex pubkey of m/48'/<c>'/0'/0').
func (id *Identity) UserID() string { return id.userID }

// PGPPublicKey returns the armored OpenPGP public key for this identity.
func (id *Identity) PGPPublicKey() string { return id.pgpPubArm }

// PGPEntity returns the OpenPGP entity for signing and decryption.
func (id *Identity) PGPEntity() *openpgp.Entity { return id.pgpEntity }

// SignPeachUserMessage signs utf8(message) with the Peach ID key using compact
// 64-byte low-S ECDSA (r || s) over sha256(message), hex-encoded.
// This matches bitcoinjs-lib / @bitcoinerlab/secp256k1 ecc.sign(sha256(msg), priv).
func (id *Identity) SignPeachUserMessage(message string) string {
	digest := sha256.Sum256([]byte(message))
	return signCompactHex(id.mainKey, digest[:])
}

// VerifyPeachUserSignature verifies a compact 64-byte hex ECDSA signature over
// sha256(utf8(message)) against a compressed hex secp256k1 public key (userID).
func VerifyPeachUserSignature(message, userIDHex, sigHex string) bool {
	pubBytes, err := hex.DecodeString(strings.TrimSpace(userIDHex))
	if err != nil {
		return false
	}
	pub, err := btcec.ParsePubKey(pubBytes)
	if err != nil {
		return false
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil || len(sigBytes) != 64 {
		return false
	}
	var r, s btcec.ModNScalar
	if r.SetByteSlice(sigBytes[:32]) || s.SetByteSlice(sigBytes[32:]) {
		return false
	}
	if r.IsZero() || s.IsZero() {
		return false
	}
	sig := ecdsa.NewSignature(&r, &s)
	digest := sha256.Sum256([]byte(message))
	return sig.Verify(digest[:], pub)
}

// ProvenPGPPublicKeys keeps only PGP public keys whose Peach ID proof verifies
// over sha256(publicKey) exactly as received (no trimming).
func ProvenPGPPublicKeys(userID string, keys []PGPPublicKeyProof) []string {
	out := make([]string, 0, len(keys))
	for _, entry := range keys {
		if entry.PublicKey == "" || entry.Proof == "" {
			continue
		}
		if VerifyPeachUserSignature(entry.PublicKey, userID, entry.Proof) {
			out = append(out, entry.PublicKey)
		}
	}
	return out
}

// UserProvenPGPPublicKeys returns the proven PGP public keys of a PublicUser.
func UserProvenPGPPublicKeys(u PublicUser) []string {
	keys := ProvenPGPPublicKeys(u.ID, u.PGPPublicKeys)
	if len(keys) == 0 && u.PGPPublicKey != "" && u.PGPPublicKeyProof != "" {
		if VerifyPeachUserSignature(u.PGPPublicKey, u.ID, u.PGPPublicKeyProof) {
			keys = append(keys, u.PGPPublicKey)
		}
	}
	return keys
}

// EscrowV4SellerKey derives the seller's MuSig2 key for a trade on a Buy Offer:
// m/84'/<c>'/0'/55'/6'/<buyOfferId>'
func (id *Identity) EscrowV4SellerKey(buyOfferID int64) (*btcec.PrivateKey, error) {
	idx, err := uint32OfferID(buyOfferID)
	if err != nil {
		return nil, err
	}
	return id.derivePriv([]uint32{
		hardened(84), hardened(id.network.CoinType()), hardened(0), hardened(55), hardened(6), hardened(idx),
	})
}

// EscrowV4SellerLeafKey derives the seller's refund-leaf key for a trade on a Buy Offer:
// m/84'/<c>'/0'/55'/8'/<buyOfferId>'
func (id *Identity) EscrowV4SellerLeafKey(buyOfferID int64) (*btcec.PrivateKey, error) {
	idx, err := uint32OfferID(buyOfferID)
	if err != nil {
		return nil, err
	}
	return id.derivePriv([]uint32{
		hardened(84), hardened(id.network.CoinType()), hardened(0), hardened(55), hardened(8), hardened(idx),
	})
}

// SellOfferTradeSellerKey derives the seller's MuSig2 key for a trade on a non-VIP Sell Offer:
// m/84'/<c>'/0'/55'/9'/<sellOfferId>'
func (id *Identity) SellOfferTradeSellerKey(sellOfferID int64) (*btcec.PrivateKey, error) {
	idx, err := uint32OfferID(sellOfferID)
	if err != nil {
		return nil, err
	}
	return id.derivePriv([]uint32{
		hardened(84), hardened(id.network.CoinType()), hardened(0), hardened(55), hardened(9), hardened(idx),
	})
}

// SellOfferTradeSellerLeafKey derives the seller's refund-leaf key for a non-VIP Sell Offer:
// m/84'/<c>'/0'/55'/10'/<sellOfferId>'
func (id *Identity) SellOfferTradeSellerLeafKey(sellOfferID int64) (*btcec.PrivateKey, error) {
	idx, err := uint32OfferID(sellOfferID)
	if err != nil {
		return nil, err
	}
	return id.derivePriv([]uint32{
		hardened(84), hardened(id.network.CoinType()), hardened(0), hardened(55), hardened(10), hardened(idx),
	})
}

// SellOfferTradeBuyerKey derives the buyer's key for a trade on a non-VIP Sell Offer:
// m/84'/<c>'/0'/55'/11/<sellOfferId>
func (id *Identity) SellOfferTradeBuyerKey(sellOfferID int64) (*btcec.PrivateKey, error) {
	idx, err := uint32OfferID(sellOfferID)
	if err != nil {
		return nil, err
	}
	return id.derivePriv([]uint32{
		hardened(84), hardened(id.network.CoinType()), hardened(0), hardened(55), 11, idx,
	})
}

// BuyOfferWalletKey derives the buyer's key for their own Buy Offer:
// m/84'/<c>'/0'/55'/5/<buyOfferId>
func (id *Identity) BuyOfferWalletKey(buyOfferID int64) (*btcec.PrivateKey, error) {
	idx, err := uint32OfferID(buyOfferID)
	if err != nil {
		return nil, err
	}
	return id.derivePriv([]uint32{
		hardened(84), hardened(id.network.CoinType()), hardened(0), hardened(55), 5, idx,
	})
}

// SellOfferEscrowKey derives the seller's escrow key for a Sell Offer (v2/v5):
// m/84'/<c>'/0'/55'/3/<sellOfferId>
func (id *Identity) SellOfferEscrowKey(sellOfferID int64) (*btcec.PrivateKey, error) {
	idx, err := uint32OfferID(sellOfferID)
	if err != nil {
		return nil, err
	}
	return id.derivePriv([]uint32{
		hardened(84), hardened(id.network.CoinType()), hardened(0), hardened(55), 3, idx,
	})
}

// NonceSealKey derives the master nonce-sealing private key:
// m/84'/<c>'/0'/55'/7'
func (id *Identity) NonceSealKey() (*btcec.PrivateKey, error) {
	return id.derivePriv([]uint32{
		hardened(84), hardened(id.network.CoinType()), hardened(0), hardened(55), hardened(7),
	})
}

// OwnEscrowV4Keys derives our (MuSig2 key, leaf key) pair for a contract.
func (id *Identity) OwnEscrowV4Keys(contract *Contract, role string) (musigKey, leafKey *btcec.PrivateKey, err error) {
	if contract == nil {
		return nil, nil, errors.New("peach: nil contract")
	}
	if contract.EscrowV4 != nil && contract.EscrowV4.OriginSellOfferID != nil {
		originID := *contract.EscrowV4.OriginSellOfferID
		if role == "buyer" {
			k, err := id.SellOfferTradeBuyerKey(originID)
			return k, k, err
		}
		mk, err := id.SellOfferTradeSellerKey(originID)
		if err != nil {
			return nil, nil, err
		}
		lk, err := id.SellOfferTradeSellerLeafKey(originID)
		return mk, lk, err
	}
	if contract.BuyOffer69ID == nil {
		return nil, nil, errors.New("peach: contract missing buyOffer69Id and originSellOfferId")
	}
	buyID := *contract.BuyOffer69ID
	if role == "buyer" {
		k, err := id.BuyOfferWalletKey(buyID)
		return k, k, err
	}
	mk, err := id.EscrowV4SellerKey(buyID)
	if err != nil {
		return nil, nil, err
	}
	lk, err := id.EscrowV4SellerLeafKey(buyID)
	return mk, lk, err
}

func (id *Identity) derivePriv(path []uint32) (*btcec.PrivateKey, error) {
	ext, err := derivePath(id.root, path)
	if err != nil {
		return nil, err
	}
	return ext.ECPrivKey()
}

func hardened(i uint32) uint32 {
	return hdkeychain.HardenedKeyStart + i
}

func derivePath(root *hdkeychain.ExtendedKey, path []uint32) (*hdkeychain.ExtendedKey, error) {
	cur := root
	for _, idx := range path {
		next, err := cur.Derive(idx)
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

func uint32OfferID(id int64) (uint32, error) {
	if id < 0 || id >= int64(hdkeychain.HardenedKeyStart) {
		return 0, fmt.Errorf("peach: offer id %d out of BIP32 child range", id)
	}
	return uint32(id), nil
}

// ParseNumericOfferID parses a Peach numeric offer id (or contract id's prefix).
func ParseNumericOfferID(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, errors.New("peach: empty offer id")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("peach: invalid numeric offer id %q", raw)
	}
	return id, nil
}

// SellOfferIDFromContract extracts the sell offer id prefix from "<sellOfferId>-<buyOfferId>".
func SellOfferIDFromContract(contractID string) string {
	parts := strings.SplitN(strings.TrimSpace(contractID), "-", 2)
	return parts[0]
}

// signCompactHex signs a 32-byte digest with RFC6979 low-S ECDSA and returns 64-byte compact hex.
func signCompactHex(priv *btcec.PrivateKey, digest []byte) string {
	sig := ecdsa.Sign(priv, digest)
	var out [64]byte
	r, s := sig.R(), sig.S()
	rBytes := r.Bytes()
	sBytes := s.Bytes()
	copy(out[:32], rBytes[:])
	copy(out[32:], sBytes[:])
	return hex.EncodeToString(out[:])
}

package peach

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"golang.org/x/crypto/ripemd160"
)

const (
	escrowSecretBytes     = 20
	rbfSequence           = uint32(0xfffffffd)
	escrowTxVersion       = int32(2)
	musigPubNonceBytes    = musig2.PubNonceSize
	musigSecNonceBytes    = musig2.SecNonceSize
)

// EscrowV4Keys holds the public components that uniquely define an Escrow V4
// P2TR output: MuSig2(buyer, seller) internal key + two hashlocked Tapscript
// dispute leaves.
type EscrowV4Keys struct {
	BuyerPublicKey      string
	SellerPublicKey     string
	SellerLeafPublicKey string
	BuyerSecretHash     string
	SellerSecretHash    string
}

// EscrowV4Output is the reconstructed P2TR escrow address, script, Taproot
// script root, leaf hashes, and sorted MuSig2 pubkeys.
type EscrowV4Output struct {
	Address        string
	OutputScript   []byte
	InternalPubKey *btcec.PublicKey
	OutputPubKey   *btcec.PublicKey
	SortedPubKeys  []*btcec.PublicKey
	ScriptRoot     []byte
	BuyerLeafHash  chainhash.Hash
	SellerLeafHash chainhash.Hash
}

// SignedEscrowV4 is a verified seller-submitted Escrow V4 descriptor.
type SignedEscrowV4 struct {
	EscrowV4Keys
	SellerPublicNonce   string
	ReturnAddress       string
	ReleaseFeeRate      int
	PeachFeeAddress     string
	SellerDataSignature string
	OriginSellOfferID   *int64
	MoveTxID            string
}

// NonceSession identifies the single signing session a MuSig2 seller nonce is
// allowed to sign.
type NonceSession struct {
	SellerPublicNonce string
	BuyerPublicNonce  string
	MsgHex            string
}

// NonceUseGuard prevents a MuSig2 secret nonce from ever signing two different
// (buyerPublicNonce, msg) sessions, which would leak the seller's MuSig2 key.
type NonceUseGuard interface {
	ClaimNonceSession(session NonceSession) error
}

// MemoryNonceGuard is a thread-safe in-memory NonceUseGuard.
type MemoryNonceGuard struct {
	mu   sync.Mutex
	used map[string]NonceSession
}

// NewMemoryNonceGuard creates an empty MemoryNonceGuard.
func NewMemoryNonceGuard() *MemoryNonceGuard {
	return &MemoryNonceGuard{used: make(map[string]NonceSession)}
}

// ClaimNonceSession allows re-signing the exact same session (idempotent retry)
// and rejects any attempt to reuse the same seller nonce on a different session.
func (g *MemoryNonceGuard) ClaimNonceSession(s NonceSession) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if prev, ok := g.used[s.SellerPublicNonce]; ok {
		if prev.BuyerPublicNonce == s.BuyerPublicNonce && prev.MsgHex == s.MsgHex {
			return nil
		}
		return errors.New("peach: NONCE_ALREADY_USED")
	}
	g.used[s.SellerPublicNonce] = s
	return nil
}

func hash160(b []byte) []byte {
	s := sha256.Sum256(b)
	r := ripemd160.New()
	_, _ = r.Write(s[:])
	return r.Sum(nil)
}

func buildEscrowV4LeafScript(secretHash []byte, pubKey *btcec.PublicKey) ([]byte, error) {
	if len(secretHash) != escrowSecretBytes {
		return nil, errors.New("peach: INVALID_ESCROW_V4: secret hash must be 20 bytes")
	}
	xOnly := schnorr.SerializePubKey(pubKey)
	return txscript.NewScriptBuilder().
		AddOp(txscript.OP_HASH160).
		AddData(secretHash).
		AddOp(txscript.OP_EQUALVERIFY).
		AddData(xOnly).
		AddOp(txscript.OP_CHECKSIG).
		Script()
}

// BuildEscrowV4 rebuilds the Escrow V4 P2TR output from its public parts,
// matching peach-app's getEscrowV4 and Peach's backend identically:
//
//	internal key  MuSig2(buyer, seller)
//	leaf "buyer"  OP_HASH160 <h(sellerSecret)> OP_EQUALVERIFY <buyer>      OP_CHECKSIG
//	leaf "seller" OP_HASH160 <h(buyerSecret)>  OP_EQUALVERIFY <sellerLeaf> OP_CHECKSIG
func BuildEscrowV4(keys EscrowV4Keys, net Network) (*EscrowV4Output, error) {
	buyerPKBytes, err := hex.DecodeString(strings.TrimSpace(keys.BuyerPublicKey))
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: decode buyer pubkey: %w", err)
	}
	sellerPKBytes, err := hex.DecodeString(strings.TrimSpace(keys.SellerPublicKey))
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: decode seller pubkey: %w", err)
	}
	sellerLeafPKBytes, err := hex.DecodeString(strings.TrimSpace(keys.SellerLeafPublicKey))
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: decode seller leaf pubkey: %w", err)
	}
	buyerSecretHash, err := hex.DecodeString(strings.TrimSpace(keys.BuyerSecretHash))
	if err != nil || len(buyerSecretHash) != escrowSecretBytes {
		return nil, errors.New("peach: INVALID_ESCROW_V4: invalid buyerSecretHash")
	}
	sellerSecretHash, err := hex.DecodeString(strings.TrimSpace(keys.SellerSecretHash))
	if err != nil || len(sellerSecretHash) != escrowSecretBytes {
		return nil, errors.New("peach: INVALID_ESCROW_V4: invalid sellerSecretHash")
	}

	buyerPK, err := btcec.ParsePubKey(buyerPKBytes)
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: parse buyer pubkey: %w", err)
	}
	sellerPK, err := btcec.ParsePubKey(sellerPKBytes)
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: parse seller pubkey: %w", err)
	}
	sellerLeafPK, err := btcec.ParsePubKey(sellerLeafPKBytes)
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: parse seller leaf pubkey: %w", err)
	}

	buyerLeafScript, err := buildEscrowV4LeafScript(sellerSecretHash, buyerPK)
	if err != nil {
		return nil, err
	}
	sellerLeafScript, err := buildEscrowV4LeafScript(buyerSecretHash, sellerLeafPK)
	if err != nil {
		return nil, err
	}
	buyerLeaf := txscript.NewBaseTapLeaf(buyerLeafScript)
	sellerLeaf := txscript.NewBaseTapLeaf(sellerLeafScript)
	tree := txscript.AssembleTaprootScriptTree(buyerLeaf, sellerLeaf)
	rootHash := tree.RootNode.TapHash()

	pubKeys := []*btcec.PublicKey{buyerPK, sellerPK}
	sortedKeys := sortCompressedPubKeys(pubKeys)
	aggKey, _, _, err := musig2.AggregateKeys(
		sortedKeys,
		false, // already sorted in BIP-327 compressed-key order
		musig2.WithTaprootKeyTweak(rootHash[:]),
	)
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: musig2 key agg: %w", err)
	}

	outputXOnly := schnorr.SerializePubKey(aggKey.FinalKey)
	addr, err := btcutil.NewAddressTaproot(outputXOnly, net.ChainParams())
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: taproot address: %w", err)
	}
	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, fmt.Errorf("peach: INVALID_ESCROW_V4: taproot script: %w", err)
	}

	return &EscrowV4Output{
		Address:        addr.EncodeAddress(),
		OutputScript:   pkScript,
		InternalPubKey: aggKey.PreTweakedKey,
		OutputPubKey:   aggKey.FinalKey,
		SortedPubKeys:  sortedKeys,
		ScriptRoot:     rootHash[:],
		BuyerLeafHash:  buyerLeaf.TapHash(),
		SellerLeafHash: sellerLeaf.TapHash(),
	}, nil
}

// sortCompressedPubKeys sorts secp256k1 public keys in lexicographical order of
// their 33-byte compressed encoding (BIP-327 KeySort).
func sortCompressedPubKeys(keys []*btcec.PublicKey) []*btcec.PublicKey {
	out := make([]*btcec.PublicKey, len(keys))
	copy(out, keys)
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if bytes.Compare(out[j].SerializeCompressed(), out[i].SerializeCompressed()) < 0 {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// Canonical JSON message structs (field order is part of Peach's signature spec!).

type escrowV4SellerDataPayload struct {
	Type                string  `json:"type"`
	ContractID          string  `json:"contractId"`
	BuyerID             string  `json:"buyerId"`
	SellerPublicKey     string  `json:"sellerPublicKey"`
	SellerLeafPublicKey string  `json:"sellerLeafPublicKey"`
	SellerPublicNonce   string  `json:"sellerPublicNonce"`
	ReleaseFeeRate      int     `json:"releaseFeeRate"`
	ReturnAddress       string  `json:"returnAddress"`
	PeachFeeAddress     *string `json:"peachFeeAddress"`
}

type escrowV4SellerDataFromSellOfferPayload struct {
	Type                string  `json:"type"`
	ContractID          string  `json:"contractId"`
	BuyerID             string  `json:"buyerId"`
	SellerPublicKey     string  `json:"sellerPublicKey"`
	SellerLeafPublicKey string  `json:"sellerLeafPublicKey"`
	SellerPublicNonce   string  `json:"sellerPublicNonce"`
	ReleaseFeeRate      int     `json:"releaseFeeRate"`
	ReturnAddress       string  `json:"returnAddress"`
	PeachFeeAddress     *string `json:"peachFeeAddress"`
	OriginSellOfferID   int64   `json:"originSellOfferId"`
	MoveTxID            string  `json:"moveTxId"`
}

type escrowV4BuyerReleasePayload struct {
	Type             string `json:"type"`
	ContractID       string `json:"contractId"`
	BuyerID          string `json:"buyerId"`
	SellerID         string `json:"sellerId"`
	ReleaseAddress   string `json:"releaseAddress"`
	BuyerPublicNonce string `json:"buyerPublicNonce"`
	ReleaseSighash   string `json:"releaseSighash"`
}

// EscrowV4SellerDataMessage returns the exact canonical JSON string signed by
// the seller when submitting Escrow V4 seller data for a Buy Offer trade.
func EscrowV4SellerDataMessage(contractID, buyerID, sellerPubKey, sellerLeafPubKey, sellerPubNonce string, releaseFeeRate int, returnAddress, peachFeeAddress string) string {
	var feeAddr *string
	if peachFeeAddress != "" {
		feeAddr = &peachFeeAddress
	}
	b, _ := json.Marshal(escrowV4SellerDataPayload{
		Type:                "peachEscrowV4SellerData",
		ContractID:          contractID,
		BuyerID:             buyerID,
		SellerPublicKey:     sellerPubKey,
		SellerLeafPublicKey: sellerLeafPubKey,
		SellerPublicNonce:   sellerPubNonce,
		ReleaseFeeRate:      releaseFeeRate,
		ReturnAddress:       returnAddress,
		PeachFeeAddress:     feeAddr,
	})
	return string(b)
}

// EscrowV4SellerDataFromSellOfferMessage returns the exact canonical JSON
// signed by the seller on a non-VIP Sell Offer trade moved to Escrow V4.
func EscrowV4SellerDataFromSellOfferMessage(contractID, buyerID, sellerPubKey, sellerLeafPubKey, sellerPubNonce string, releaseFeeRate int, returnAddress, peachFeeAddress string, originSellOfferID int64, moveTxID string) string {
	var feeAddr *string
	if peachFeeAddress != "" {
		feeAddr = &peachFeeAddress
	}
	b, _ := json.Marshal(escrowV4SellerDataFromSellOfferPayload{
		Type:                "peachEscrowV4SellerDataFromSellOffer",
		ContractID:          contractID,
		BuyerID:             buyerID,
		SellerPublicKey:     sellerPubKey,
		SellerLeafPublicKey: sellerLeafPubKey,
		SellerPublicNonce:   sellerPubNonce,
		ReleaseFeeRate:      releaseFeeRate,
		ReturnAddress:       returnAddress,
		PeachFeeAddress:     feeAddr,
		OriginSellOfferID:   originSellOfferID,
		MoveTxID:            moveTxID,
	})
	return string(b)
}

// EscrowV4BuyerReleaseMessage returns the exact canonical JSON signed by the
// buyer at "payment made" binding releaseAddress, buyerPublicNonce, and sighash.
func EscrowV4BuyerReleaseMessage(contractID, buyerID, sellerID, releaseAddress, buyerPublicNonce, releaseSighash string) string {
	b, _ := json.Marshal(escrowV4BuyerReleasePayload{
		Type:             "peachEscrowV4BuyerRelease",
		ContractID:       contractID,
		BuyerID:          buyerID,
		SellerID:         sellerID,
		ReleaseAddress:   releaseAddress,
		BuyerPublicNonce: buyerPublicNonce,
		ReleaseSighash:   releaseSighash,
	})
	return string(b)
}

// GetSignedEscrowV4 validates the seller's Peach ID signature over the Escrow V4
// contract parameters.
func GetSignedEscrowV4(contract *Contract) (*SignedEscrowV4, error) {
	if contract == nil || contract.EscrowV4 == nil {
		return nil, errors.New("peach: MISSING_DATA")
	}
	d := contract.EscrowV4
	isFromSellOffer := d.OriginSellOfferID != nil
	if !d.SellerDataSubmitted ||
		d.SellerPublicKey == "" ||
		d.SellerLeafPublicKey == "" ||
		d.SellerSecretHash == "" ||
		d.SellerPublicNonce == "" ||
		d.ReturnAddress == "" ||
		d.ReleaseFeeRate <= 0 ||
		d.PeachFeeAddress == "" ||
		d.SellerDataSignature == "" ||
		(isFromSellOffer && d.MoveTxID == "") {
		return nil, errors.New("peach: ESCROW_NOT_CREATED")
	}
	var msg string
	if isFromSellOffer {
		msg = EscrowV4SellerDataFromSellOfferMessage(
			contract.ID, contract.Buyer.ID, d.SellerPublicKey, d.SellerLeafPublicKey,
			d.SellerPublicNonce, d.ReleaseFeeRate, d.ReturnAddress, d.PeachFeeAddress,
			*d.OriginSellOfferID, d.MoveTxID,
		)
	} else {
		msg = EscrowV4SellerDataMessage(
			contract.ID, contract.Buyer.ID, d.SellerPublicKey, d.SellerLeafPublicKey,
			d.SellerPublicNonce, d.ReleaseFeeRate, d.ReturnAddress, d.PeachFeeAddress,
		)
	}
	if !VerifyPeachUserSignature(msg, contract.Seller.ID, d.SellerDataSignature) {
		return nil, errors.New("peach: INVALID_SELLER_DATA_SIGNATURE")
	}
	return &SignedEscrowV4{
		EscrowV4Keys: EscrowV4Keys{
			BuyerPublicKey:      d.BuyerPublicKey,
			SellerPublicKey:     d.SellerPublicKey,
			SellerLeafPublicKey: d.SellerLeafPublicKey,
			BuyerSecretHash:     d.BuyerSecretHash,
			SellerSecretHash:    d.SellerSecretHash,
		},
		SellerPublicNonce:   d.SellerPublicNonce,
		ReturnAddress:       d.ReturnAddress,
		ReleaseFeeRate:      d.ReleaseFeeRate,
		PeachFeeAddress:     d.PeachFeeAddress,
		SellerDataSignature: d.SellerDataSignature,
		OriginSellOfferID:   d.OriginSellOfferID,
		MoveTxID:            d.MoveTxID,
	}, nil
}

func sameXOnlyHex(a, b string) bool {
	if len(a) < 2 || len(b) < 2 {
		return false
	}
	return strings.EqualFold(a[2:], b[2:])
}

// VerifyEscrowV4 verifies that contract.Escrow is the exact P2TR address built
// from MuSig2(buyer, seller) + the two hashlocked dispute leaves with our own
// keys in our own positions and a valid seller Peach ID signature.
func VerifyEscrowV4(contract *Contract, role string, ownPubKey, ownLeafPubKey *btcec.PublicKey, net Network) (*EscrowV4Output, *SignedEscrowV4, error) {
	keys, err := GetSignedEscrowV4(contract)
	if err != nil {
		return nil, nil, err
	}
	ownHex := hex.EncodeToString(ownPubKey.SerializeCompressed())
	ownLeafHex := hex.EncodeToString(ownLeafPubKey.SerializeCompressed())
	if role == "buyer" {
		if !strings.EqualFold(keys.BuyerPublicKey, ownHex) {
			return nil, nil, errors.New("peach: ESCROW_KEY_MISMATCH")
		}
	} else {
		if !strings.EqualFold(keys.SellerPublicKey, ownHex) || !strings.EqualFold(keys.SellerLeafPublicKey, ownLeafHex) {
			return nil, nil, errors.New("peach: ESCROW_KEY_MISMATCH")
		}
	}
	if strings.EqualFold(keys.BuyerPublicKey, keys.SellerPublicKey) ||
		sameXOnlyHex(keys.SellerLeafPublicKey, keys.SellerPublicKey) ||
		sameXOnlyHex(keys.SellerLeafPublicKey, keys.BuyerPublicKey) {
		return nil, nil, errors.New("peach: INVALID_ESCROW_V4")
	}
	escrow, err := BuildEscrowV4(keys.EscrowV4Keys, net)
	if err != nil {
		return nil, nil, err
	}
	if !strings.EqualFold(escrow.Address, strings.TrimSpace(contract.Escrow)) {
		return nil, nil, fmt.Errorf("peach: ESCROW_ADDRESS_MISMATCH (got %s, computed %s)", contract.Escrow, escrow.Address)
	}
	return escrow, keys, nil
}

// ComputeReleaseFeeRate computes the capped release fee rate (sat/vB) matching
// peach-app's getReleaseFeeRate(amount).
func ComputeReleaseFeeRate(amountSats int64, halfHourFee float64) int {
	highestForAmount := int(math.Floor((float64(amountSats) * MaxReleaseMiningFeeShare) / MaxReleaseVSize))
	rate := int(math.Ceil(halfHourFee))
	if rate > MaxReleaseFeeRate {
		rate = MaxReleaseFeeRate
	}
	if highestForAmount < rate {
		rate = highestForAmount
	}
	if rate < 1 {
		rate = 1
	}
	return rate
}

// ExpectedPeachFee computes the Peach fee in satoshis for an escrow v4 release
// and rejects rates above MaxPeachFee.
func ExpectedPeachFee(amountSats int64, buyerFee float64) (int64, error) {
	if buyerFee > MaxPeachFee || buyerFee < 0 {
		return 0, errors.New("peach: INVALID_RELEASE: fee exceeds maximum")
	}
	if buyerFee == 0 {
		return 0, nil
	}
	return int64(math.Ceil(float64(amountSats) * buyerFee)), nil
}

// CreateEscrowV4SellerData builds the seller's Escrow V4 registration payload
// for POST /v1/contract/:id/escrowV4/seller.
func (id *Identity) CreateEscrowV4SellerData(
	contract *Contract,
	returnAddress string,
	releaseFeeRate int,
	peachPGPPubKey string,
) (*EscrowV4SellerData, string, error) {
	if contract == nil || contract.EscrowVersion != EscrowVersionV4 || contract.EscrowV4 == nil {
		return nil, "", errors.New("peach: contract is not escrow v4")
	}
	if contract.EscrowV4.SellerDataSubmitted {
		return nil, "", errors.New("peach: ESCROW_ALREADY_CREATED")
	}
	if strings.TrimSpace(contract.EscrowV4.PeachFeeAddress) == "" {
		return nil, "", errors.New("peach: missing peachFeeAddress on contract")
	}
	returnAddress = strings.TrimSpace(returnAddress)
	if returnAddress == "" {
		return nil, "", errors.New("peach: returnAddress is required")
	}
	if releaseFeeRate < 1 || releaseFeeRate > MaxReleaseFeeRate {
		return nil, "", fmt.Errorf("peach: releaseFeeRate %d out of bounds [1,%d]", releaseFeeRate, MaxReleaseFeeRate)
	}

	escrowKey, leafKey, err := id.OwnEscrowV4Keys(contract, "seller")
	if err != nil {
		return nil, "", err
	}
	sellerPubKeyHex := hex.EncodeToString(escrowKey.PubKey().SerializeCompressed())
	sellerLeafPubKeyHex := hex.EncodeToString(leafKey.PubKey().SerializeCompressed())

	nonces, err := musig2.GenNonces(
		musig2.WithPublicKey(escrowKey.PubKey()),
		musig2.WithNonceSecretKeyAux(escrowKey),
	)
	if err != nil {
		return nil, "", fmt.Errorf("peach: generate musig2 nonces: %w", err)
	}
	pubNonceHex := hex.EncodeToString(nonces.PubNonce[:])
	sealedNonce, err := id.SealSellerNonce(contract.ID, pubNonceHex, nonces.SecNonce[:])
	if err != nil {
		return nil, "", fmt.Errorf("peach: seal seller nonce: %w", err)
	}

	secretRaw := make([]byte, escrowSecretBytes)
	if _, err := rand.Read(secretRaw); err != nil {
		return nil, "", fmt.Errorf("peach: random escrow secret: %w", err)
	}
	secretHex := hex.EncodeToString(secretRaw)
	secretHashHex := hex.EncodeToString(hash160(secretRaw))

	secretEnc, secretSig, err := id.SignAndEncrypt(secretHex, []string{peachPGPPubKey})
	if err != nil {
		return nil, "", fmt.Errorf("peach: encrypt escrow secret: %w", err)
	}

	msg := EscrowV4SellerDataMessage(
		contract.ID,
		contract.Buyer.ID,
		sellerPubKeyHex,
		sellerLeafPubKeyHex,
		pubNonceHex,
		releaseFeeRate,
		returnAddress,
		contract.EscrowV4.PeachFeeAddress,
	)
	sig := id.SignPeachUserMessage(msg)

	return &EscrowV4SellerData{
		SellerPublicKey:        sellerPubKeyHex,
		SellerLeafPublicKey:    sellerLeafPubKeyHex,
		EscrowSecretEncrypted:  secretEnc,
		EscrowSecretSignature:  secretSig,
		MusigPublicNonce:       pubNonceHex,
		MusigSecretNonceSealed: sealedNonce,
		ReturnAddress:          returnAddress,
		ReleaseFeeRate:         releaseFeeRate,
		SellerDataSignature:    sig,
	}, secretHashHex, nil
}

// BuildEscrowV4ReleaseTx builds the exact unsigned Escrow V4 release
// transaction, matching buildEscrowV4Release in peach-app byte-for-byte.
func BuildEscrowV4ReleaseTx(
	funding FundingStatus,
	releaseAddress string,
	peachFeeAddress string,
	peachFeeSats int64,
	feeRate int,
	net Network,
) (*wire.MsgTx, error) {
	if len(funding.TxIDs) != 1 || len(funding.Vouts) != 1 || len(funding.Amounts) != 1 {
		return nil, errors.New("peach: MULTIPLE_FUNDING_OUTPUTS")
	}
	params := net.ChainParams()
	txHash, err := chainhash.NewHashFromStr(strings.TrimSpace(funding.TxIDs[0]))
	if err != nil {
		return nil, fmt.Errorf("peach: invalid funding txid: %w", err)
	}
	relAddr, err := btcutil.DecodeAddress(strings.TrimSpace(releaseAddress), params)
	if err != nil {
		return nil, fmt.Errorf("peach: invalid release address: %w", err)
	}
	relScript, err := txscript.PayToAddrScript(relAddr)
	if err != nil {
		return nil, err
	}
	var feeScript []byte
	if peachFeeSats > 0 {
		feeAddr, err := btcutil.DecodeAddress(strings.TrimSpace(peachFeeAddress), params)
		if err != nil {
			return nil, fmt.Errorf("peach: invalid peach fee address: %w", err)
		}
		feeScript, err = txscript.PayToAddrScript(feeAddr)
		if err != nil {
			return nil, err
		}
	}

	build := func(miningFee int64) (*wire.MsgTx, error) {
		payout := funding.Amounts[0] - peachFeeSats - miningFee
		if payout <= DustLimit {
			return nil, errors.New("peach: INSUFFICIENT_FUNDS")
		}
		tx := wire.NewMsgTx(escrowTxVersion)
		tx.LockTime = 0
		in := wire.NewTxIn(wire.NewOutPoint(txHash, funding.Vouts[0]), nil, nil)
		in.Sequence = rbfSequence
		tx.AddTxIn(in)
		tx.AddTxOut(wire.NewTxOut(payout, relScript))
		if peachFeeSats > 0 {
			tx.AddTxOut(wire.NewTxOut(peachFeeSats, feeScript))
		}
		return tx, nil
	}

	dummy, err := build(0)
	if err != nil {
		return nil, err
	}
	// Unsigned tx has no witness, so virtualSize == SerializeSizeNoWitness.
	signedVSize := int64(dummy.SerializeSizeStripped()) + KeyPathWitnessVSize
	miningFee := signedVSize * int64(feeRate)
	return build(miningFee)
}

// SerializeTxHex returns the lowercase hex serialization of tx.
func SerializeTxHex(tx *wire.MsgTx) (string, error) {
	var buf bytes.Buffer
	if err := tx.SerializeNoWitness(&buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf.Bytes()), nil
}

// ReleaseSighash computes the BIP-341 SIGHASH_DEFAULT key-path sighash for
// input 0 of the single-input release transaction.
func ReleaseSighash(tx *wire.MsgTx, escrowOutputScript []byte, amountSats int64) ([32]byte, error) {
	var zero [32]byte
	if len(tx.TxIn) != 1 {
		return zero, errors.New("peach: MULTIPLE_FUNDING_OUTPUTS")
	}
	prevFetcher := txscript.NewCannedPrevOutputFetcher(escrowOutputScript, amountSats)
	sigHashes := txscript.NewTxSigHashes(tx, prevFetcher)
	hash, err := txscript.CalcTaprootSignatureHash(sigHashes, txscript.SigHashDefault, tx, 0, prevFetcher)
	if err != nil {
		return zero, fmt.Errorf("peach: calc taproot sighash: %w", err)
	}
	var out [32]byte
	copy(out[:], hash)
	return out, nil
}

// VerifyFundingOutput checks that rawTxHex parses to a transaction whose txid,
// output index, value, and scriptPubKey match the funding output and rebuilt
// escrow output script.
func VerifyFundingOutput(rawTxHex string, funding FundingStatus, escrowOutputScript []byte, expectedAmount int64) error {
	if len(funding.TxIDs) != 1 || len(funding.Vouts) != 1 || len(funding.Amounts) != 1 {
		return errors.New("peach: MULTIPLE_FUNDING_OUTPUTS")
	}
	if funding.Amounts[0] != expectedAmount {
		return errors.New("peach: INVALID_RELEASE: funding amount mismatch")
	}
	raw, err := hex.DecodeString(strings.TrimSpace(rawTxHex))
	if err != nil {
		return fmt.Errorf("peach: FUNDING_CHECK_FAILED: decode raw tx: %w", err)
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("peach: FUNDING_CHECK_FAILED: parse tx: %w", err)
	}
	if !strings.EqualFold(tx.TxHash().String(), strings.TrimSpace(funding.TxIDs[0])) {
		return errors.New("peach: INVALID_RELEASE: txid mismatch")
	}
	vout := int(funding.Vouts[0])
	if vout < 0 || vout >= len(tx.TxOut) {
		return errors.New("peach: INVALID_RELEASE: vout out of range")
	}
	out := tx.TxOut[vout]
	if out.Value != expectedAmount || !bytes.Equal(out.PkScript, escrowOutputScript) {
		return errors.New("peach: INVALID_RELEASE: funding output script or value mismatch")
	}
	return nil
}

// CreateEscrowV4SellerSignature verifies the contract, escrow, buyer release
// transaction, buyer Peach ID signature, optional raw funding transaction, and
// one-shot nonce guard, then produces the seller's 32-byte hex MuSig2 partial
// signature for POST /v1/contract/:id/payment/confirm.
func (id *Identity) CreateEscrowV4SellerSignature(
	contract *Contract,
	funding FundingStatus,
	rawFundingTxHex string,
	guard NonceUseGuard,
) (string, error) {
	if contract == nil || contract.EscrowV4 == nil || contract.EscrowV4.Release == nil {
		return "", errors.New("peach: MISSING_DATA: contract missing escrowV4 release")
	}
	if strings.TrimSpace(contract.ReleaseAddress) == "" {
		return "", errors.New("peach: MISSING_DATA: contract missing releaseAddress")
	}
	escrowKey, leafKey, err := id.OwnEscrowV4Keys(contract, "seller")
	if err != nil {
		return "", err
	}
	escrow, keys, err := VerifyEscrowV4(contract, "seller", escrowKey.PubKey(), leafKey.PubKey(), id.network)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(rawFundingTxHex) != "" {
		if err := VerifyFundingOutput(rawFundingTxHex, funding, escrow.OutputScript, contract.Amount); err != nil {
			return "", err
		}
	} else {
		if len(funding.TxIDs) != 1 || len(funding.Vouts) != 1 || len(funding.Amounts) != 1 || funding.Amounts[0] != contract.Amount {
			return "", errors.New("peach: INVALID_RELEASE: funding output mismatch")
		}
	}

	rel := contract.EscrowV4.Release
	if !strings.EqualFold(rel.SellerPublicNonce, keys.SellerPublicNonce) {
		return "", errors.New("peach: INVALID_RELEASE: sellerPublicNonce mismatch")
	}
	peachFeeSats, err := ExpectedPeachFee(contract.Amount, contract.BuyerFee)
	if err != nil {
		return "", err
	}
	expectedTx, err := BuildEscrowV4ReleaseTx(
		funding, contract.ReleaseAddress, keys.PeachFeeAddress, peachFeeSats, keys.ReleaseFeeRate, id.network,
	)
	if err != nil {
		return "", err
	}
	expectedHex, err := SerializeTxHex(expectedTx)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(expectedHex, strings.TrimSpace(rel.ReleaseTx)) {
		return "", errors.New("peach: INVALID_RELEASE: releaseTx does not match expected transaction")
	}

	msg, err := ReleaseSighash(expectedTx, escrow.OutputScript, funding.Amounts[0])
	if err != nil {
		return "", err
	}
	msgHex := hex.EncodeToString(msg[:])

	buyerMsg := EscrowV4BuyerReleaseMessage(
		contract.ID,
		contract.Buyer.ID,
		contract.Seller.ID,
		contract.ReleaseAddress,
		rel.BuyerPublicNonce,
		msgHex,
	)
	if !VerifyPeachUserSignature(buyerMsg, contract.Buyer.ID, rel.ReleaseAddressContractSignature) {
		return "", errors.New("peach: INVALID_RELEASE_ADDRESS_SIGNATURE")
	}

	buyerPubNonceBytes, err := hex.DecodeString(strings.TrimSpace(rel.BuyerPublicNonce))
	if err != nil || len(buyerPubNonceBytes) != musigPubNonceBytes {
		return "", errors.New("peach: INVALID_RELEASE: invalid buyerPublicNonce")
	}
	sellerPubNonceBytes, err := hex.DecodeString(strings.TrimSpace(keys.SellerPublicNonce))
	if err != nil || len(sellerPubNonceBytes) != musigPubNonceBytes {
		return "", errors.New("peach: INVALID_RELEASE: invalid sellerPublicNonce")
	}

	if guard != nil {
		if err := guard.ClaimNonceSession(NonceSession{
			SellerPublicNonce: keys.SellerPublicNonce,
			BuyerPublicNonce:  rel.BuyerPublicNonce,
			MsgHex:            msgHex,
		}); err != nil {
			return "", err
		}
	}

	secNonceBytes, err := id.UnsealSellerNonce(contract.ID, keys.SellerPublicNonce, rel.SellerSecretNonceSealed)
	if err != nil {
		return "", err
	}
	if len(secNonceBytes) != musigSecNonceBytes {
		return "", ErrInvalidSealedNonce
	}

	var buyerPubNonce, sellerPubNonce [musigPubNonceBytes]byte
	copy(buyerPubNonce[:], buyerPubNonceBytes)
	copy(sellerPubNonce[:], sellerPubNonceBytes)

	var secNonce [musigSecNonceBytes]byte
	copy(secNonce[:], secNonceBytes)

	// Sanity check: secret nonce's embedded pubkey must match our escrow key.
	if !bytes.Equal(secNonce[64:], escrowKey.PubKey().SerializeCompressed()) {
		return "", ErrInvalidSealedNonce
	}

	combinedNonce, err := musig2.AggregateNonces([][musigPubNonceBytes]byte{buyerPubNonce, sellerPubNonce})
	if err != nil {
		return "", fmt.Errorf("peach: aggregate musig2 nonces: %w", err)
	}

	partialSig, err := musig2.Sign(
		secNonce,
		escrowKey,
		combinedNonce,
		escrow.SortedPubKeys,
		msg,
		musig2.WithTaprootSignTweak(escrow.ScriptRoot),
	)
	if err != nil {
		return "", fmt.Errorf("peach: musig2 partial sign: %w", err)
	}
	sBytes := partialSig.S.Bytes()
	return hex.EncodeToString(sBytes[:]), nil
}

// BuyerEscrowV4ReleaseResult holds the buyer's half of the Escrow V4 release
// (used for buyer/maker flows and end-to-end cryptographic verification tests).
type BuyerEscrowV4ReleaseResult struct {
	EscrowV4ReleaseTx               string
	MusigPublicNonce                string
	MusigPartialSignature           string
	ReleaseAddressContractSignature string
}

// CreateEscrowV4BuyerRelease constructs the buyer's unsigned release
// transaction, MuSig2 partial signature, and Peach ID binding signature.
func (id *Identity) CreateEscrowV4BuyerRelease(
	contract *Contract,
	funding FundingStatus,
	releaseAddress string,
) (*BuyerEscrowV4ReleaseResult, error) {
	buyerKey, _, err := id.OwnEscrowV4Keys(contract, "buyer")
	if err != nil {
		return nil, err
	}
	escrow, keys, err := VerifyEscrowV4(contract, "buyer", buyerKey.PubKey(), buyerKey.PubKey(), id.network)
	if err != nil {
		return nil, err
	}
	if keys.ReleaseFeeRate > MaxReleaseFeeRate {
		return nil, errors.New("peach: INVALID_RELEASE: fee rate too high")
	}
	peachFeeSats, err := ExpectedPeachFee(contract.Amount, contract.BuyerFee)
	if err != nil {
		return nil, err
	}
	tx, err := BuildEscrowV4ReleaseTx(
		funding, releaseAddress, keys.PeachFeeAddress, peachFeeSats, keys.ReleaseFeeRate, id.network,
	)
	if err != nil {
		return nil, err
	}
	txHex, err := SerializeTxHex(tx)
	if err != nil {
		return nil, err
	}
	msg, err := ReleaseSighash(tx, escrow.OutputScript, funding.Amounts[0])
	if err != nil {
		return nil, err
	}

	sellerPubNonceBytes, err := hex.DecodeString(strings.TrimSpace(keys.SellerPublicNonce))
	if err != nil || len(sellerPubNonceBytes) != musigPubNonceBytes {
		return nil, errors.New("peach: INVALID_RELEASE: invalid sellerPublicNonce")
	}
	buyerNonces, err := musig2.GenNonces(
		musig2.WithPublicKey(buyerKey.PubKey()),
		musig2.WithNonceSecretKeyAux(buyerKey),
		musig2.WithNonceMessageAux(msg),
	)
	if err != nil {
		return nil, fmt.Errorf("peach: buyer musig2 nonce: %w", err)
	}
	var sellerPubNonce [musigPubNonceBytes]byte
	copy(sellerPubNonce[:], sellerPubNonceBytes)
	combinedNonce, err := musig2.AggregateNonces([][musigPubNonceBytes]byte{buyerNonces.PubNonce, sellerPubNonce})
	if err != nil {
		return nil, fmt.Errorf("peach: aggregate nonces: %w", err)
	}
	partialSig, err := musig2.Sign(
		buyerNonces.SecNonce,
		buyerKey,
		combinedNonce,
		escrow.SortedPubKeys,
		msg,
		musig2.WithTaprootSignTweak(escrow.ScriptRoot),
	)
	if err != nil {
		return nil, fmt.Errorf("peach: buyer musig2 partial sign: %w", err)
	}
	sBytes := partialSig.S.Bytes()
	buyerPubNonceHex := hex.EncodeToString(buyerNonces.PubNonce[:])
	normAddr := normalizeBech32Address(releaseAddress)
	addrSig := id.SignPeachUserMessage(EscrowV4BuyerReleaseMessage(
		contract.ID,
		contract.Buyer.ID,
		contract.Seller.ID,
		normAddr,
		buyerPubNonceHex,
		hex.EncodeToString(msg[:]),
	))

	return &BuyerEscrowV4ReleaseResult{
		EscrowV4ReleaseTx:               txHex,
		MusigPublicNonce:                buyerPubNonceHex,
		MusigPartialSignature:           hex.EncodeToString(sBytes[:]),
		ReleaseAddressContractSignature: addrSig,
	}, nil
}

// BuildEscrowV4LeafSpendTx builds an unsigned transaction spending every
// funding output of an Escrow V4 via a dispute/refund leaf.
func BuildEscrowV4LeafSpendTx(funding FundingStatus, payoutAddress string, feeRate int, net Network) (*wire.MsgTx, error) {
	if len(funding.TxIDs) == 0 || len(funding.Vouts) != len(funding.TxIDs) || len(funding.Amounts) != len(funding.TxIDs) {
		return nil, errors.New("peach: MISSING_DATA")
	}
	if feeRate < 1 {
		feeRate = 1
	}
	params := net.ChainParams()
	addr, err := btcutil.DecodeAddress(strings.TrimSpace(payoutAddress), params)
	if err != nil {
		return nil, fmt.Errorf("peach: invalid payout address: %w", err)
	}
	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, err
	}
	var total int64
	for _, a := range funding.Amounts {
		total += a
	}

	build := func(miningFee int64) (*wire.MsgTx, error) {
		payout := total - miningFee
		if payout <= DustLimit {
			return nil, errors.New("peach: INSUFFICIENT_FUNDS")
		}
		tx := wire.NewMsgTx(escrowTxVersion)
		for i, txid := range funding.TxIDs {
			h, err := chainhash.NewHashFromStr(strings.TrimSpace(txid))
			if err != nil {
				return nil, fmt.Errorf("peach: invalid funding txid %q: %w", txid, err)
			}
			in := wire.NewTxIn(wire.NewOutPoint(h, funding.Vouts[i]), nil, nil)
			in.Sequence = rbfSequence
			tx.AddTxIn(in)
		}
		tx.AddTxOut(wire.NewTxOut(payout, pkScript))
		return tx, nil
	}

	dummy, err := build(0)
	if err != nil {
		return nil, err
	}
	witnessVSize := float64(len(funding.TxIDs)*DisputeLeafWitnessWeight+SegwitMarkerWeight) / 4.0
	signedVSize := int64(math.Ceil(float64(dummy.SerializeSizeStripped()) + witnessVSize))
	miningFee := signedVSize * int64(feeRate)
	return build(miningFee)
}

// SignEscrowV4Leaf signs every input of a leaf-spend transaction with the
// untweaked leaf private key (BIP-342 script-path SIGHASH_DEFAULT) and returns
// one 64-byte Schnorr signature hex per input.
func SignEscrowV4Leaf(tx *wire.MsgTx, escrowOutputScript []byte, amounts []int64, leafHash chainhash.Hash, leafPrivKey *btcec.PrivateKey) ([]string, error) {
	if len(amounts) != len(tx.TxIn) {
		return nil, errors.New("peach: MISSING_DATA: amounts length mismatch")
	}
	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(tx.TxIn))
	for i, in := range tx.TxIn {
		prevOuts[in.PreviousOutPoint] = wire.NewTxOut(amounts[i], escrowOutputScript)
	}
	fetcher := txscript.NewMultiPrevOutFetcher(prevOuts)
	sigHashes := txscript.NewTxSigHashes(tx, fetcher)
	sigs := make([]string, len(tx.TxIn))
	for i := range tx.TxIn {
		// Compute BIP-342 sighash directly using the exact leafHash.
		hash, err := calcTapscriptSighashFromLeafHash(sigHashes, tx, i, fetcher, leafHash)
		if err != nil {
			return nil, fmt.Errorf("peach: calc leaf sighash input %d: %w", i, err)
		}
		sig, err := schnorr.Sign(leafPrivKey, hash)
		if err != nil {
			return nil, fmt.Errorf("peach: schnorr sign leaf input %d: %w", i, err)
		}
		sigs[i] = hex.EncodeToString(sig.Serialize())
	}
	return sigs, nil
}

// SignEscrowV4LeafWithScript signs every input of a leaf-spend transaction
// using the actual leaf script (preferred helper for btcd's CalcTapscriptSignaturehash).
func SignEscrowV4LeafWithScript(tx *wire.MsgTx, escrowOutputScript []byte, amounts []int64, leafScript []byte, leafPrivKey *btcec.PrivateKey) ([]string, error) {
	if len(amounts) != len(tx.TxIn) {
		return nil, errors.New("peach: MISSING_DATA: amounts length mismatch")
	}
	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(tx.TxIn))
	for i, in := range tx.TxIn {
		prevOuts[in.PreviousOutPoint] = wire.NewTxOut(amounts[i], escrowOutputScript)
	}
	fetcher := txscript.NewMultiPrevOutFetcher(prevOuts)
	sigHashes := txscript.NewTxSigHashes(tx, fetcher)
	leaf := txscript.NewBaseTapLeaf(leafScript)
	sigs := make([]string, len(tx.TxIn))
	for i := range tx.TxIn {
		hash, err := txscript.CalcTapscriptSignaturehash(sigHashes, txscript.SigHashDefault, tx, i, fetcher, leaf)
		if err != nil {
			return nil, fmt.Errorf("peach: calc leaf sighash input %d: %w", i, err)
		}
		sig, err := schnorr.Sign(leafPrivKey, hash)
		if err != nil {
			return nil, fmt.Errorf("peach: schnorr sign leaf input %d: %w", i, err)
		}
		sigs[i] = hex.EncodeToString(sig.Serialize())
	}
	return sigs, nil
}

// calcTapscriptSighashFromLeafHash implements BIP-342 tapscript sighash using a
// precomputed leaf hash (matching txscript.CalcTapscriptSignaturehash).
func calcTapscriptSighashFromLeafHash(sigHashes *txscript.TxSigHashes, tx *wire.MsgTx, idx int, fetcher txscript.PrevOutputFetcher, leafHash chainhash.Hash) ([]byte, error) {
	// Rebuild via Tapscript ext flag = 1: tagHash("TapSighash", 0x00 || common || leafHash || 0x00 || 0xffffffff).
	// Compute common taproot sighash bytes by building the BIP-341 preimage directly.
	var sigMsg bytes.Buffer
	sigMsg.WriteByte(0x00) // epoch 0
	sigMsg.WriteByte(byte(txscript.SigHashDefault))
	var tmp4 [4]byte
	tmp4[0] = byte(tx.Version)
	tmp4[1] = byte(tx.Version >> 8)
	tmp4[2] = byte(tx.Version >> 16)
	tmp4[3] = byte(tx.Version >> 24)
	sigMsg.Write(tmp4[:])
	tmp4[0] = byte(tx.LockTime)
	tmp4[1] = byte(tx.LockTime >> 8)
	tmp4[2] = byte(tx.LockTime >> 16)
	tmp4[3] = byte(tx.LockTime >> 24)
	sigMsg.Write(tmp4[:])

	sigMsg.Write(sigHashes.HashPrevOutsV1[:])
	sigMsg.Write(sigHashes.HashInputAmountsV1[:])
	sigMsg.Write(sigHashes.HashInputScriptsV1[:])
	sigMsg.Write(sigHashes.HashSequenceV1[:])
	sigMsg.Write(sigHashes.HashOutputsV1[:])

	sigMsg.WriteByte(0x02) // spend_type = (ext_flag=1 << 1) | annex_present=0
	tmp4[0] = byte(idx)
	tmp4[1] = byte(idx >> 8)
	tmp4[2] = byte(idx >> 16)
	tmp4[3] = byte(idx >> 24)
	sigMsg.Write(tmp4[:])

	// BIP-342 extension: leaf_hash(32) || key_version(0x00) || codesep_pos(0xffffffff)
	sigMsg.Write(leafHash[:])
	sigMsg.WriteByte(0x00)
	sigMsg.Write([]byte{0xff, 0xff, 0xff, 0xff})

	tagged := chainhash.TaggedHash(chainhash.TagTapSighash, sigMsg.Bytes())
	return tagged[:], nil
}

// BuyOfferTradeDetails is the canonical JSON signed by both traders on a
// non-instant-trade Buy Offer trade request.
type BuyOfferTradeDetails struct {
	OfferType     string  `json:"offerType"`
	Buyer         string  `json:"buyer"`
	Seller        string  `json:"seller"`
	OfferID       int64   `json:"offerId"`
	PaymentMethod string  `json:"paymentMethod"`
	Amount        string  `json:"amount"`
	Price         float64 `json:"price"`
	Premium       float64 `json:"premium"`
	Currency      string  `json:"currency"`
}

// CreateBuyOfferTradeDetails serializes, encrypts (to both traders' proven PGP
// keys), and signs the trade details for a Buy Offer trade request.
func (id *Identity) CreateBuyOfferTradeDetails(
	details BuyOfferTradeDetails,
	buyer PublicUser,
	seller PublicUser,
) (encrypted, signature string, err error) {
	details.OfferType = "buyOffer"
	plaintext, err := json.Marshal(details)
	if err != nil {
		return "", "", err
	}
	buyerKeys := UserProvenPGPPublicKeys(buyer)
	if len(buyerKeys) == 0 {
		return "", "", errors.New("peach: buyer has no proven PGP public key")
	}
	sellerKeys := UserProvenPGPPublicKeys(seller)
	if len(sellerKeys) == 0 {
		sellerKeys = []string{id.PGPPublicKey()}
	}
	recipients := append(buyerKeys, sellerKeys...)
	return id.SignAndEncrypt(string(plaintext), recipients)
}

// VerifyContractTradeDetails verifies encryptedTradeDetails on a non-instant-trade
// Buy Offer contract before signing the release.
func (id *Identity) VerifyContractTradeDetails(contract *Contract) error {
	if contract == nil {
		return errors.New("peach: nil contract")
	}
	// Instant trades carry no encryptedTradeDetails.
	if contract.EncryptedTradeDetails == "" && !contract.ValidateEncryptedTradeDetails {
		return nil
	}
	if contract.EncryptedTradeDetails == "" || contract.EncryptedTradeDetailsSellerSignature == "" || contract.EncryptedTradeDetailsBuyerSignature == "" {
		return errors.New("peach: INVALID_CONTRACT_TRADE_DETAILS: missing trade details or signatures")
	}
	plaintext, err := id.DecryptAsymmetric(contract.EncryptedTradeDetails)
	if err != nil {
		return fmt.Errorf("peach: INVALID_CONTRACT_TRADE_DETAILS: decrypt: %w", err)
	}
	if !VerifyDetached(plaintext, contract.EncryptedTradeDetailsSellerSignature, UserProvenPGPPublicKeys(contract.Seller)) {
		return errors.New("peach: INVALID_CONTRACT_TRADE_DETAILS: seller signature invalid")
	}
	if !VerifyDetached(plaintext, contract.EncryptedTradeDetailsBuyerSignature, UserProvenPGPPublicKeys(contract.Buyer)) {
		return errors.New("peach: INVALID_CONTRACT_TRADE_DETAILS: buyer signature invalid")
	}
	var details BuyOfferTradeDetails
	if err := json.Unmarshal([]byte(plaintext), &details); err != nil {
		return fmt.Errorf("peach: INVALID_CONTRACT_TRADE_DETAILS: parse JSON: %w", err)
	}
	if details.OfferType != "buyOffer" ||
		details.Buyer != contract.Buyer.ID ||
		details.Seller != contract.Seller.ID ||
		details.Amount != fmt.Sprintf("%d", contract.Amount) {
		return errors.New("peach: INVALID_CONTRACT_TRADE_DETAILS: fields mismatch")
	}
	if contract.BuyOffer69ID != nil && details.OfferID != *contract.BuyOffer69ID {
		return errors.New("peach: INVALID_CONTRACT_TRADE_DETAILS: offerId mismatch")
	}
	return nil
}

// VerifyBuyerReleaseAddress checks the buyer's Peach ID binding over their
// release address when contract.MustValidateBuyerReleaseProofs is true.
func VerifyBuyerReleaseAddress(contract *Contract) error {
	if contract == nil || !contract.MustValidateBuyerReleaseProofs {
		return nil
	}
	if strings.TrimSpace(contract.ReleaseAddress) == "" ||
		strings.TrimSpace(contract.PeachUserSignature) == "" {
		return errors.New("peach: INVALID_RELEASE_ADDRESS_SIGNATURE: missing proofs")
	}
	if len(contract.Buyer.ID) < 8 {
		return errors.New("peach: INVALID_RELEASE_ADDRESS_SIGNATURE: invalid buyer id")
	}
	msg := fmt.Sprintf("I confirm that only I, peach%s, control the address %s",
		contract.Buyer.ID[:8], normalizeBech32Address(contract.ReleaseAddress))
	if !VerifyPeachUserSignature(msg, contract.Buyer.ID, contract.PeachUserSignature) {
		return errors.New("peach: INVALID_RELEASE_ADDRESS_SIGNATURE: peach user signature invalid")
	}
	return nil
}

func normalizeBech32Address(addr string) string {
	trimmed := strings.TrimSpace(addr)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bc1") || strings.HasPrefix(lower, "tb1") || strings.HasPrefix(lower, "bcrt1") {
		return lower
	}
	return trimmed
}

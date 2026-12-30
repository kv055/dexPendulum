package peach

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

const (
	testSellerMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	testBuyerMnemonic  = "zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo wrong"
	testPeachMnemonic  = "legal winner thank year wave sausage worth useful legal winner thank yellow"
)

func mustTestIdentity(t *testing.T, mnemonic string, net Network) *Identity {
	t.Helper()
	id, err := NewIdentityFromMnemonic(mnemonic, IdentityOptions{Network: net})
	if err != nil {
		t.Fatalf("NewIdentityFromMnemonic: %v", err)
	}
	return id
}

func makePublicUser(id *Identity) PublicUser {
	pub := id.PGPPublicKey()
	proof := id.SignPeachUserMessage(pub)
	return PublicUser{
		ID:                id.UserID(),
		PGPPublicKey:      pub,
		PGPPublicKeyProof: proof,
		PGPPublicKeys:     []PGPPublicKeyProof{{PublicKey: pub, Proof: proof}},
	}
}

func TestIdentityDeterministicAndPGPRoundTrip(t *testing.T) {
	id1 := mustTestIdentity(t, testSellerMnemonic, NetworkMainnet)
	id2 := mustTestIdentity(t, testSellerMnemonic, NetworkMainnet)
	if id1.UserID() != id2.UserID() {
		t.Fatalf("userID mismatch: %s vs %s", id1.UserID(), id2.UserID())
	}
	if len(id1.UserID()) != 66 {
		t.Fatalf("expected 66-char compressed pubkey hex, got %d (%s)", len(id1.UserID()), id1.UserID())
	}
	if id1.PGPPublicKey() != id2.PGPPublicKey() {
		t.Fatalf("deterministic PGP public key differed across instantiations")
	}

	msg := "Peach Registration 1700000000000"
	sig := id1.SignPeachUserMessage(msg)
	if len(sig) != 128 {
		t.Fatalf("expected 128-char compact signature hex, got %d", len(sig))
	}
	if !VerifyPeachUserSignature(msg, id1.UserID(), sig) {
		t.Fatal("VerifyPeachUserSignature failed on valid signature")
	}
	if VerifyPeachUserSignature(msg+"!", id1.UserID(), sig) {
		t.Fatal("VerifyPeachUserSignature accepted tampered message")
	}

	buyer := mustTestIdentity(t, testBuyerMnemonic, NetworkMainnet)
	enc, pgpSig, err := id1.SignAndEncrypt("hello peach", []string{id1.PGPPublicKey(), buyer.PGPPublicKey()})
	if err != nil {
		t.Fatalf("SignAndEncrypt: %v", err)
	}
	for name, dec := range map[string]*Identity{"seller": id1, "buyer": buyer} {
		plain, err := dec.DecryptAsymmetric(enc)
		if err != nil {
			t.Fatalf("%s DecryptAsymmetric: %v", name, err)
		}
		if plain != "hello peach" {
			t.Fatalf("%s plaintext = %q, want hello peach", name, plain)
		}
	}
	if !VerifyDetached("hello peach", pgpSig, []string{id1.PGPPublicKey()}) {
		t.Fatal("VerifyDetached failed on valid signature")
	}
	if VerifyDetached("hello peach", pgpSig, []string{buyer.PGPPublicKey()}) {
		t.Fatal("VerifyDetached accepted wrong signer key")
	}

	symKey := strings.Repeat("ab", 32)
	symEnc, symSig, err := id1.SignAndEncryptSymmetric(`{"iban":"DE89370400440532013000"}`, symKey)
	if err != nil {
		t.Fatalf("SignAndEncryptSymmetric: %v", err)
	}
	plainSym, err := DecryptSymmetric(symEnc, symKey)
	if err != nil {
		t.Fatalf("DecryptSymmetric: %v", err)
	}
	if plainSym != `{"iban":"DE89370400440532013000"}` {
		t.Fatalf("DecryptSymmetric = %q", plainSym)
	}
	if !VerifyDetached(plainSym, symSig, []string{id1.PGPPublicKey()}) {
		t.Fatal("symmetric detached signature failed")
	}
}

func TestNonceSealMatchesPeachV2Spec(t *testing.T) {
	id := mustTestIdentity(t, testSellerMnemonic, NetworkRegtest)
	other := mustTestIdentity(t, testBuyerMnemonic, NetworkRegtest)
	contractID := "12-34"
	pubNonce := strings.Repeat("02", 66)
	secNonce := bytes.Repeat([]byte{0xab}, 97)

	sealed1, err := id.SealSellerNonce(contractID, pubNonce, secNonce)
	if err != nil {
		t.Fatalf("SealSellerNonce: %v", err)
	}
	sealed2, err := id.SealSellerNonce(contractID, pubNonce, secNonce)
	if err != nil {
		t.Fatalf("SealSellerNonce 2: %v", err)
	}
	re := regexp.MustCompile(`^v2:[0-9a-f]{32}:(?:[0-9a-f]{32}){1,16}:[0-9a-f]{64}$`)
	if !re.MatchString(sealed1) {
		t.Fatalf("sealed format mismatch: %s", sealed1)
	}
	if sealed1 == sealed2 {
		t.Fatal("SealSellerNonce reused IV")
	}
	got, err := id.UnsealSellerNonce(contractID, pubNonce, sealed1)
	if err != nil {
		t.Fatalf("UnsealSellerNonce: %v", err)
	}
	if !bytes.Equal(got, secNonce) {
		t.Fatal("unsealed secret nonce mismatch")
	}

	// Wrong contract, wrong pubNonce, wrong seed, tampered parts.
	if _, err := id.UnsealSellerNonce("12-35", pubNonce, sealed1); err == nil {
		t.Fatal("expected error for wrong contractID")
	}
	if _, err := id.UnsealSellerNonce(contractID, strings.Repeat("03", 66), sealed1); err == nil {
		t.Fatal("expected error for wrong pubNonce")
	}
	if _, err := other.UnsealSellerNonce(contractID, pubNonce, sealed1); err == nil {
		t.Fatal("expected error for wrong seed")
	}
	parts := strings.Split(sealed1, ":")
	flip := func(s string) string {
		if s[0] == '0' {
			return "1" + s[1:]
		}
		return "0" + s[1:]
	}
	for _, tampered := range []string{
		strings.Join([]string{parts[0], flip(parts[1]), parts[2], parts[3]}, ":"),
		strings.Join([]string{parts[0], parts[1], flip(parts[2]), parts[3]}, ":"),
		strings.Join([]string{parts[0], parts[1], parts[2], flip(parts[3])}, ":"),
		strings.Join([]string{"v1", parts[1], parts[2], parts[3]}, ":"),
		"-----BEGIN PGP MESSAGE-----",
	} {
		if _, err := id.UnsealSellerNonce(contractID, pubNonce, tampered); err == nil {
			t.Fatalf("expected error for tampered sealed nonce %q", tampered)
		}
	}
}

func TestPaymentDataHashingAndAccountMapping(t *testing.T) {
	pd, err := BuildPaymentDataFromAccount("instantSepa", AccountPayoutInfo{
		Provider:  "N26",
		OwnerName: "Ada Lovelace",
		BankDetails: map[string]string{
			"iban": "de89 3704 0044 0532 0130 00",
			"bic":  "COBADEFFXXX",
		},
	})
	if err != nil {
		t.Fatalf("BuildPaymentDataFromAccount: %v", err)
	}
	if pd["iban"] != "DE89370400440532013000" {
		t.Fatalf("iban = %q", pd["iban"])
	}
	hashes := HashPaymentData(pd)
	// beneficiary and bic are in doNotHash -> only iban is hashed.
	if len(hashes) != 1 {
		t.Fatalf("expected 1 hash (iban only), got %d: %v", len(hashes), hashes)
	}

	if _, err := BuildPaymentDataFromAccount("sepa", AccountPayoutInfo{Provider: "Bank"}); err == nil {
		t.Fatal("expected missing IBAN error")
	}

	m, err := MatchOfferPaymentMethod("SEPA Instant", "EUR", map[string][]string{"EUR": {"sepa", "instantSepa"}})
	if err != nil || m != "instantSepa" {
		t.Fatalf("MatchOfferPaymentMethod = (%q, %v), want instantSepa", m, err)
	}
	m, err = MatchOfferPaymentMethod("National Transfer", "EUR", map[string][]string{"EUR": {"nationalTransferDE"}})
	if err != nil || m != "nationalTransferDE" {
		t.Fatalf("MatchOfferPaymentMethod nationalTransfer = (%q, %v)", m, err)
	}
}

// TestEscrowV4EndToEndMuSig2AndLeafSpend exercises the full cryptographic
// lifecycle of Peach Escrow V4 and verifies BOTH the MuSig2 key-path release
// and the seller dispute/refund tapscript leaf-spend against btcd's Taproot
// consensus script engine!
func TestEscrowV4EndToEndMuSig2AndLeafSpend(t *testing.T) {
	net := NetworkRegtest
	seller := mustTestIdentity(t, testSellerMnemonic, net)
	buyer := mustTestIdentity(t, testBuyerMnemonic, net)
	peachServer := mustTestIdentity(t, testPeachMnemonic, net)

	buyOfferID := int64(4242)
	contractID := "100-4242"

	buyerKey, err := buyer.BuyOfferWalletKey(buyOfferID)
	if err != nil {
		t.Fatalf("BuyOfferWalletKey: %v", err)
	}
	buyerSecret := bytes.Repeat([]byte{0x42}, 20)
	buyerSecretHashHex := hex.EncodeToString(hash160(buyerSecret))

	// Valid regtest Taproot addresses for fee, return, and buyer release.
	feeKey, _ := btcec.NewPrivateKey()
	retKey, _ := btcec.NewPrivateKey()
	relKey, _ := btcec.NewPrivateKey()
	p2trAddr := func(k *btcec.PrivateKey) string {
		a, err := btcutil.NewAddressTaproot(schnorr.SerializePubKey(txscript.ComputeTaprootKeyNoScript(k.PubKey())), net.ChainParams())
		if err != nil {
			t.Fatal(err)
		}
		return a.EncodeAddress()
	}
	peachFeeAddr := p2trAddr(feeKey)
	returnAddr := p2trAddr(retKey)
	releaseAddr := p2trAddr(relKey)

	contract := &Contract{
		ID:            contractID,
		Seller:        makePublicUser(seller),
		Buyer:         makePublicUser(buyer),
		Amount:        100_000,
		Currency:      "EUR",
		Price:         95.50,
		BuyerFee:      0.02,
		EscrowVersion: EscrowVersionV4,
		BuyOffer69ID:  &buyOfferID,
		EscrowV4: &EscrowV4ContractInfo{
			BuyerPublicKey:  hex.EncodeToString(buyerKey.PubKey().SerializeCompressed()),
			BuyerSecretHash: buyerSecretHashHex,
			PeachFeeAddress: peachFeeAddr,
		},
	}

	// Step 1: Seller builds and submits EscrowV4SellerData.
	feeRate := ComputeReleaseFeeRate(contract.Amount, 4.2)
	sellerData, sellerSecretHash, err := seller.CreateEscrowV4SellerData(contract, returnAddr, feeRate, peachServer.PGPPublicKey())
	if err != nil {
		t.Fatalf("CreateEscrowV4SellerData: %v", err)
	}

	// Verify Peach server can decrypt the seller's dispute secret and hash160 matches.
	decryptedSecretHex, err := peachServer.DecryptAsymmetric(sellerData.EscrowSecretEncrypted)
	if err != nil {
		t.Fatalf("peach decrypt seller secret: %v", err)
	}
	decryptedSecretBytes, err := hex.DecodeString(decryptedSecretHex)
	if err != nil || hex.EncodeToString(hash160(decryptedSecretBytes)) != sellerSecretHash {
		t.Fatalf("decrypted seller secret hash mismatch")
	}

	// Simulate Peach backend building the Escrow V4 address and storing sellerData on contract.
	escrowOut, err := BuildEscrowV4(EscrowV4Keys{
		BuyerPublicKey:      contract.EscrowV4.BuyerPublicKey,
		SellerPublicKey:     sellerData.SellerPublicKey,
		SellerLeafPublicKey: sellerData.SellerLeafPublicKey,
		BuyerSecretHash:     buyerSecretHashHex,
		SellerSecretHash:    sellerSecretHash,
	}, net)
	if err != nil {
		t.Fatalf("BuildEscrowV4: %v", err)
	}
	contract.Escrow = escrowOut.Address
	contract.EscrowV4.SellerDataSubmitted = true
	contract.EscrowV4.SellerPublicKey = sellerData.SellerPublicKey
	contract.EscrowV4.SellerLeafPublicKey = sellerData.SellerLeafPublicKey
	contract.EscrowV4.SellerSecretHash = sellerSecretHash
	contract.EscrowV4.SellerPublicNonce = sellerData.MusigPublicNonce
	contract.EscrowV4.ReturnAddress = sellerData.ReturnAddress
	contract.EscrowV4.ReleaseFeeRate = sellerData.ReleaseFeeRate
	contract.EscrowV4.SellerDataSignature = sellerData.SellerDataSignature

	// Both buyer and seller independently verify the Escrow V4 address & signature.
	sellerKey, sellerLeafKey, err := seller.OwnEscrowV4Keys(contract, "seller")
	if err != nil {
		t.Fatalf("OwnEscrowV4Keys: %v", err)
	}
	if _, _, err := VerifyEscrowV4(contract, "seller", sellerKey.PubKey(), sellerLeafKey.PubKey(), net); err != nil {
		t.Fatalf("seller VerifyEscrowV4: %v", err)
	}
	if _, _, err := VerifyEscrowV4(contract, "buyer", buyerKey.PubKey(), buyerKey.PubKey(), net); err != nil {
		t.Fatalf("buyer VerifyEscrowV4: %v", err)
	}

	// Step 2: Construct a real funding transaction paying contract.Amount to escrowOut.OutputScript.
	var prevHash chainhash.Hash
	fundingTx := wire.NewMsgTx(2)
	fundingTx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&prevHash, 0), nil, nil))
	fundingTx.AddTxOut(wire.NewTxOut(contract.Amount, escrowOut.OutputScript))
	fundingTxHex, err := SerializeTxHex(fundingTx)
	if err != nil {
		t.Fatalf("serialize funding tx: %v", err)
	}
	funding := FundingStatus{
		Status:  "FUNDED",
		TxIDs:   []string{fundingTx.TxHash().String()},
		Vouts:   []uint32{0},
		Amounts: []int64{contract.Amount},
	}

	// Step 3: Buyer confirms payment made and produces buyer partial sig + release tx.
	buyerHalf, err := buyer.CreateEscrowV4BuyerRelease(contract, funding, releaseAddr)
	if err != nil {
		t.Fatalf("CreateEscrowV4BuyerRelease: %v", err)
	}
	contract.ReleaseAddress = releaseAddr
	contract.EscrowV4.BuyerHasSigned = true
	contract.EscrowV4.Release = &EscrowV4Release{
		ReleaseTx:                       buyerHalf.EscrowV4ReleaseTx,
		BuyerPublicNonce:                buyerHalf.MusigPublicNonce,
		ReleaseAddressContractSignature: buyerHalf.ReleaseAddressContractSignature,
		SellerPublicNonce:               sellerData.MusigPublicNonce,
		SellerSecretNonceSealed:         sellerData.MusigSecretNonceSealed,
	}

	// Step 4: Seller confirms fiat received and signs partial sig.
	guard := NewMemoryNonceGuard()
	if sig, err := seller.CreateEscrowV4SellerSignature(contract, funding, fundingTxHex, nil); err == nil || sig != "" {
		t.Fatal("signed without a nonce guard")
	}
	if sig, err := seller.CreateEscrowV4SellerSignature(contract, funding, "", guard); err == nil || sig != "" {
		t.Fatal("signed without the raw funding transaction")
	}
	if sig, err := seller.CreateEscrowV4SellerSignature(contract, funding, fundingTxHex, brokenNonceGuard{}); !errors.Is(err, ErrNonceClaimUnavailable) || sig != "" {
		t.Fatalf("signed although the claim was not stored: %v", err)
	}
	if len(guard.used) != 0 {
		t.Fatal("a refused release claimed the nonce")
	}
	sellerPartialHex, err := seller.CreateEscrowV4SellerSignature(contract, funding, fundingTxHex, guard)
	if err != nil {
		t.Fatalf("CreateEscrowV4SellerSignature: %v", err)
	}
	// Idempotent re-sign of the exact same session succeeds.
	sellerPartialHex2, err := seller.CreateEscrowV4SellerSignature(contract, funding, fundingTxHex, guard)
	if err != nil || sellerPartialHex2 != sellerPartialHex {
		t.Fatalf("idempotent re-sign failed: %v", err)
	}
	// Reusing the seller nonce on a different buyer nonce/msg MUST fail!
	if err := guard.ClaimNonceSession(NonceSession{
		SellerPublicNonce: sellerData.MusigPublicNonce,
		BuyerPublicNonce:  strings.Repeat("03", 66),
		MsgHex:            strings.Repeat("ff", 32),
	}); !errors.Is(err, ErrNonceAlreadyUsed) {
		t.Fatal("expected NONCE_ALREADY_USED when reusing seller nonce on a different session")
	}

	// Step 5: Aggregate buyer + seller MuSig2 partial signatures (as Peach server does)
	// and execute btcd's Taproot consensus script engine!
	rawRelBytes, _ := hex.DecodeString(buyerHalf.EscrowV4ReleaseTx)
	relTx := wire.NewMsgTx(2)
	if err := relTx.Deserialize(bytes.NewReader(rawRelBytes)); err != nil {
		t.Fatalf("deserialize release tx: %v", err)
	}
	sighash, err := ReleaseSighash(relTx, escrowOut.OutputScript, contract.Amount)
	if err != nil {
		t.Fatalf("ReleaseSighash: %v", err)
	}
	var buyerPubNonce, sellerPubNonce [musig2.PubNonceSize]byte
	bNB, _ := hex.DecodeString(buyerHalf.MusigPublicNonce)
	sNB, _ := hex.DecodeString(sellerData.MusigPublicNonce)
	copy(buyerPubNonce[:], bNB)
	copy(sellerPubNonce[:], sNB)
	combinedNonce, err := musig2.AggregateNonces([][musig2.PubNonceSize]byte{buyerPubNonce, sellerPubNonce})
	if err != nil {
		t.Fatalf("AggregateNonces: %v", err)
	}
	var buyerS, sellerS btcec.ModNScalar
	bSB, _ := hex.DecodeString(buyerHalf.MusigPartialSignature)
	sSB, _ := hex.DecodeString(sellerPartialHex)
	buyerS.SetByteSlice(bSB)
	sellerS.SetByteSlice(sSB)
	combinedNonceKey, err := musig2.AggregateNonces([][musig2.PubNonceSize]byte{buyerPubNonce, sellerPubNonce})
	_ = combinedNonceKey
	// Compute R point for CombineSigs via musig2.Session or direct CombineSigsWithTaproot:
	// First verify each partial signature independently, then combine!
	var buyerPS, sellerPS musig2.PartialSignature
	buyerPS.S = &buyerS
	sellerPS.S = &sellerS
	if !buyerPS.Verify(buyerPubNonce, combinedNonce, escrowOut.SortedPubKeys, buyerKey.PubKey(), sighash, musig2.WithTaprootSignTweak(escrowOut.ScriptRoot)) {
		t.Fatal("buyer partial signature failed musig2.Verify")
	}
	if !sellerPS.Verify(sellerPubNonce, combinedNonce, escrowOut.SortedPubKeys, sellerKey.PubKey(), sighash, musig2.WithTaprootSignTweak(escrowOut.ScriptRoot)) {
		t.Fatal("seller partial signature failed musig2.Verify")
	}
	// Derive combined R point using btcec's musig2 session context helper:
	ctx, err := musig2.NewContext(sellerKey, false,
		musig2.WithKnownSigners(escrowOut.SortedPubKeys),
		musig2.WithTaprootTweakCtx(escrowOut.ScriptRoot),
	)
	if err != nil {
		t.Fatalf("musig2.NewContext: %v", err)
	}
	secNonceRaw, err := seller.UnsealSellerNonce(contractID, sellerData.MusigPublicNonce, sellerData.MusigSecretNonceSealed)
	if err != nil {
		t.Fatalf("unseal: %v", err)
	}
	var preNonces musig2.Nonces
	copy(preNonces.PubNonce[:], sellerPubNonce[:])
	copy(preNonces.SecNonce[:], secNonceRaw)
	sess, err := ctx.NewSession(musig2.WithPreGeneratedNonce(&preNonces))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	haveAll, err := sess.RegisterPubNonce(buyerPubNonce)
	if err != nil || !haveAll {
		t.Fatalf("RegisterPubNonce: haveAll=%v err=%v", haveAll, err)
	}
	if _, err := sess.Sign(sighash); err != nil {
		t.Fatalf("sess.Sign: %v", err)
	}
	haveAllSigs, err := sess.CombineSig(&buyerPS)
	if err != nil || !haveAllSigs {
		t.Fatalf("sess.CombineSig: haveAll=%v err=%v", haveAllSigs, err)
	}
	finalSig := sess.FinalSig()
	if !finalSig.Verify(sighash[:], escrowOut.OutputPubKey) {
		t.Fatal("aggregated MuSig2 Schnorr signature failed verification against Taproot output key")
	}

	// Attach witness to release tx and run Bitcoin Taproot consensus script engine!
	relTx.TxIn[0].Witness = wire.TxWitness{finalSig.Serialize()}
	prevFetcher := txscript.NewCannedPrevOutputFetcher(escrowOut.OutputScript, contract.Amount)
	sigHashes := txscript.NewTxSigHashes(relTx, prevFetcher)
	vm, err := txscript.NewEngine(
		escrowOut.OutputScript,
		relTx,
		0,
		txscript.StandardVerifyFlags,
		nil,
		sigHashes,
		contract.Amount,
		prevFetcher,
	)
	if err != nil {
		t.Fatalf("txscript.NewEngine (key path): %v", err)
	}
	if err := vm.Execute(); err != nil {
		t.Fatalf("Taproot key-path MuSig2 spend FAILED consensus verification: %v", err)
	}

	// Step 6: Also verify the seller refund Tapscript leaf spend executes cleanly!
	refundTx, err := BuildEscrowV4LeafSpendTx(funding, returnAddr, 5, net)
	if err != nil {
		t.Fatalf("BuildEscrowV4LeafSpendTx: %v", err)
	}
	buyerLeafScript, _ := buildEscrowV4LeafScript(hash160(decryptedSecretBytes), buyerKey.PubKey())
	sellerLeafScript, _ := buildEscrowV4LeafScript(buyerSecretHashBytes(t, buyerSecretHashHex), sellerLeafKey.PubKey())
	sellerLeafSigs, err := SignEscrowV4LeafWithScript(refundTx, escrowOut.OutputScript, funding.Amounts, sellerLeafScript, sellerLeafKey)
	if err != nil {
		t.Fatalf("SignEscrowV4LeafWithScript: %v", err)
	}
	sellerLeafSigBytes, _ := hex.DecodeString(sellerLeafSigs[0])
	tree := txscript.AssembleTaprootScriptTree(
		txscript.NewBaseTapLeaf(buyerLeafScript),
		txscript.NewBaseTapLeaf(sellerLeafScript),
	)
	proof := tree.LeafMerkleProofs[1]
	ctrlBlock := proof.ToControlBlock(escrowOut.InternalPubKey)
	ctrlBlockBytes, err := ctrlBlock.ToBytes()
	if err != nil {
		t.Fatalf("ctrlBlock.ToBytes: %v", err)
	}
	refundTx.TxIn[0].Witness = wire.TxWitness{
		sellerLeafSigBytes,
		buyerSecret,
		sellerLeafScript,
		ctrlBlockBytes,
	}
	refFetcher := txscript.NewCannedPrevOutputFetcher(escrowOut.OutputScript, contract.Amount)
	refSigHashes := txscript.NewTxSigHashes(refundTx, refFetcher)
	vmLeaf, err := txscript.NewEngine(
		escrowOut.OutputScript,
		refundTx,
		0,
		txscript.StandardVerifyFlags,
		nil,
		refSigHashes,
		contract.Amount,
		refFetcher,
	)
	if err != nil {
		t.Fatalf("txscript.NewEngine (leaf path): %v", err)
	}
	if err := vmLeaf.Execute(); err != nil {
		t.Fatalf("Taproot seller-leaf refund FAILED consensus verification: %v", err)
	}
}

func buyerSecretHashBytes(t *testing.T, hexStr string) []byte {
	t.Helper()
	b, err := hex.DecodeString(hexStr)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClientAuthRegisterAndChatFlow(t *testing.T) {
	seller := mustTestIdentity(t, testSellerMnemonic, NetworkRegtest)
	buyer := mustTestIdentity(t, testBuyerMnemonic, NetworkRegtest)
	registered := false
	pgpRegistered := false
	var postedChat []ChatMessage

	bundle, err := seller.EncryptPaymentDataForTrade("instantSepa", PaymentData{"iban": "DE89370400440532013000", "beneficiary": "Ada"}, "", makePublicUser(seller), makePublicUser(buyer))
	if err != nil {
		t.Fatalf("EncryptPaymentDataForTrade: %v", err)
	}
	buyerPaymentEnc, buyerPaymentSig, err := buyer.SignAndEncryptSymmetric(`{"iban":"FR7630006000011234567890189","beneficiary":"Bob"}`, bundle.SymmetricKey)
	if err != nil {
		t.Fatalf("buyer encrypt payment data: %v", err)
	}

	contract := Contract{
		ID:                        "77-88",
		Seller:                    makePublicUser(seller),
		Buyer:                     makePublicUser(buyer),
		SymmetricKeyEncrypted:     bundle.SymmetricKeyEncrypted,
		SymmetricKeySignature:     bundle.SymmetricKeySignature,
		BuyerPaymentDataEncrypted: buyerPaymentEnc,
		BuyerPaymentDataSignature: buyerPaymentSig,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/user/auth/":
			var req AuthRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !VerifyPeachUserSignature(req.Message, req.PublicKey, req.Signature) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if !registered {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"NOT_FOUND"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(AuthResponse{AccessToken: "tok-123", Expiry: 9999999999999})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/user/register":
			registered = true
			_ = json.NewEncoder(w).Encode(AuthResponse{AccessToken: "tok-reg", Expiry: 9999999999999})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/user/me":
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			u := SelfUser{PublicUser: PublicUser{ID: seller.UserID()}}
			if pgpRegistered {
				u.PublicUser = makePublicUser(seller)
			}
			_ = json.NewEncoder(w).Encode(u)
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/user":
			var req UpdateUserRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !VerifyPeachUserSignature(req.PGPPublicKey, req.PublicKey, req.Signature) {
				t.Errorf("invalid PGP proof signature")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if !VerifyDetached(req.Message, req.PGPSignature, []string{req.PGPPublicKey}) {
				t.Errorf("invalid PGP detached signature")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pgpRegistered = true
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/contract/77-88":
			_ = json.NewEncoder(w).Encode(contract)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/contract/77-88/chat":
			var body struct {
				Message   string `json:"message"`
				Signature string `json:"signature"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			postedChat = append(postedChat, ChatMessage{
				RoomID:    "contract-77-88",
				From:      seller.UserID(),
				Date:      "2026-12-25T20:00:00Z",
				Message:   body.Message,
				Signature: body.Signature,
			})
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/contract/77-88/chat":
			_ = json.NewEncoder(w).Encode(postedChat)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	client := NewClient(seller, ClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	self, err := client.EnsurePGPRegistered(t.Context())
	if err != nil {
		t.Fatalf("EnsurePGPRegistered: %v", err)
	}
	if !pgpRegistered || len(self.PGPPublicKeys) == 0 {
		t.Fatal("expected PGP key to be registered")
	}

	rawCounterparty, err := client.DecryptCounterpartyPaymentData(&contract)
	if err != nil {
		t.Fatalf("DecryptCounterpartyPaymentData: %v", err)
	}
	if !strings.Contains(string(rawCounterparty), "FR7630006000011234567890189") {
		t.Fatalf("counterparty payment data = %s", string(rawCounterparty))
	}

	if err := client.SendDecryptedChatMessage(t.Context(), "77-88", "Payment received, releasing now!"); err != nil {
		t.Fatalf("SendDecryptedChatMessage: %v", err)
	}
	msgs, err := client.GetDecryptedChatMessages(t.Context(), "77-88")
	if err != nil {
		t.Fatalf("GetDecryptedChatMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Text != "Payment received, releasing now!" || !msgs[0].Outbound {
		t.Fatalf("unexpected decrypted chat messages: %+v", msgs)
	}
}

// brokenNonceGuard stands for storage that cannot record a claim.
type brokenNonceGuard struct{}

func (brokenNonceGuard) ClaimNonceSession(NonceSession) error { return ErrNonceClaimUnavailable }

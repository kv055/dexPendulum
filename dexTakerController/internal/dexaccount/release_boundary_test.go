package dexaccount

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"commons/peach"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/bisq2"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl/escrow"
	"dexTakerController/internal/releaseerr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"golang.org/x/crypto/pbkdf2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The release worker retries an error marked releaseerr.NotSent. These tests pin
// where each venue's mark has to stop: a failure of the release call itself is
// ambiguous and must stay unmarked.

func TestReleaseBisqMarksOnlyFailuresBeforeConfirm(t *testing.T) {
	var (
		disputeState string
		getErr       error
		confirmCalls int
	)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.ForceServerCodec(rawBytesCodec{}), grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		var req []byte
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		switch method {
		case "/io.bisq.protobuffer.Trades/GetTrade":
			if getErr != nil {
				return getErr
			}
			return stream.SendMsg(encodeBisqGetTradeReply("trade-1", disputeState, "", false, false, true))
		case "/io.bisq.protobuffer.Trades/ConfirmPaymentReceived":
			confirmCalls++
			return status.Error(codes.Unavailable, "daemon restarting")
		default:
			return fmt.Errorf("unexpected method %s", method)
		}
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	r := NewReleaser(nil, bisq.NewClient(lis.Addr().String(), "pw"), nil, nil, HodlHodlEscrowConfig{})
	in := ReleaseInput{Exchange: "bisq", ContractID: "trade-1"}

	getErr = status.Error(codes.Unavailable, "daemon restarting")
	if _, err := r.Release(context.Background(), in); !errors.Is(err, releaseerr.NotSent) || errors.Is(err, releaseerr.Refused) || confirmCalls != 0 {
		t.Fatalf("unreadable trade: err=%v confirmCalls=%d, want NotSent without a refusal", err, confirmCalls)
	}
	getErr, disputeState = nil, "MEDIATION_REQUESTED"
	if _, err := r.Release(context.Background(), in); !errors.Is(err, releaseerr.Refused) || confirmCalls != 0 {
		t.Fatalf("dispute: err=%v confirmCalls=%d, want Refused", err, confirmCalls)
	}
	disputeState = "NO_DISPUTE"
	if _, err := r.Release(context.Background(), in); err == nil || errors.Is(err, releaseerr.NotSent) || confirmCalls != 1 {
		t.Fatalf("failed confirm: err=%v confirmCalls=%d, want an unmarked error", err, confirmCalls)
	}
}

func TestReleaseBisq2MarksOnlyFailedConnections(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 2 {
			panic(http.ErrAbortHandler) // The daemon received it, the answer was lost.
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	r := NewReleaser(nil, nil, nil, nil, HodlHodlEscrowConfig{}).WithBisq2(bisq2.NewClient(srv.URL, "token", nil))
	in := ReleaseInput{Exchange: "bisq2", ContractID: "trade-1"}
	for _, failure := range []string{"server error", "lost answer"} {
		if _, err := r.Release(context.Background(), in); err == nil || errors.Is(err, releaseerr.NotSent) {
			t.Fatalf("%s: err=%v, want an unmarked error", failure, err)
		}
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests=%d, want 2", got)
	}
	srv.Close()
	if _, err := r.Release(context.Background(), in); !errors.Is(err, releaseerr.NotSent) {
		t.Fatalf("daemon down: err=%v, want NotSent", err)
	}
}

// es1Seed encrypts seed the way HodlHodl's ES1 format stores it.
func es1Seed(t *testing.T, seed []byte, password string) string {
	t.Helper()
	salt, nonce := []byte("test-salt"), make([]byte, 12)
	block, err := aes.NewCipher(pbkdf2.Key([]byte(password), salt, 1000, 16, sha256.New))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("ES1:%x:%x:pbkdf2:1000", gcm.Seal(nonce, nonce, seed, nil), salt)
}

const testHodlSeed = "hodlhodl-release-boundary-test-1"

// testHodlEscrow returns the mainnet 2-of-3 escrow that HodlHodl would build
// around our key with the given index, and the secrets that sign for it.
func testHodlEscrow(t *testing.T, index uint32) (secrets HodlHodlEscrowConfig, witnessScriptHex, address string) {
	t.Helper()
	builder := txscript.NewScriptBuilder().AddOp(txscript.OP_2)
	for _, party := range []string{"hodlhodl-release-boundary-server", testHodlSeed, "hodlhodl-release-boundary-buyer1"} {
		key, err := escrow.DeriveKey([]byte(party), index)
		if err != nil {
			t.Fatal(err)
		}
		builder.AddData(key.PubKey().SerializeCompressed())
	}
	script, err := builder.AddOp(txscript.OP_3).AddOp(txscript.OP_CHECKMULTISIG).Script()
	if err != nil {
		t.Fatal(err)
	}
	program := sha256.Sum256(script)
	addr, err := btcutil.NewAddressScriptHash(append([]byte{txscript.OP_0, 32}, program[:]...), &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	return HodlHodlEscrowConfig{EncryptedSeed: es1Seed(t, []byte(testHodlSeed), "pw"), PaymentPassword: "pw"},
		hex.EncodeToString(script), addr.EncodeAddress()
}

// testHodlRelease returns an unsigned release of a 100,000 sat escrow and the
// transactions that funded it, by id.
func testHodlRelease(t *testing.T, witnessScriptHex, address string) (unsignedHex string, funding map[string]string) {
	t.Helper()
	addr, err := btcutil.DecodeAddress(address, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatal(err)
	}
	deposit := wire.NewMsgTx(2)
	deposit.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	deposit.AddTxOut(wire.NewTxOut(100_000, pkScript))
	depositHex, err := peach.SerializeTxHex(deposit)
	if err != nil {
		t.Fatal(err)
	}
	script, err := hex.DecodeString(witnessScriptHex)
	if err != nil {
		t.Fatal(err)
	}
	program, hash := sha256.Sum256(script), deposit.TxHash()
	release := wire.NewMsgTx(1)
	release.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&hash, 0), append([]byte{34, txscript.OP_0, 32}, program[:]...), nil))
	release.AddTxOut(wire.NewTxOut(98_000, []byte{txscript.OP_TRUE}))
	unsignedHex, err = peach.SerializeTxHex(release)
	if err != nil {
		t.Fatal(err)
	}
	return unsignedHex, map[string]string{hash.String(): depositHex}
}

type failingRawTxFetcher struct{}

func (failingRawTxFetcher) FetchTransactionHex(context.Context, string) (string, error) {
	return "", errors.New("bitcoin node is down")
}

func TestReleaseHodlHodlMarksOnlyFailuresBeforeSubmit(t *testing.T) {
	secrets, script, address := testHodlEscrow(t, 7)
	unsignedTx, funding := testHodlRelease(t, script, address)
	contract := hodlhodl.Contract{ID: "C1", YourRole: "seller"}
	contract.Escrow.Index, contract.Escrow.WitnessScript = 7, script

	var (
		down        string // request that fails, as "METHOD /path-suffix"
		goesToBuyer = "0.00098000"
		submits     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			submits++
		}
		method, suffix, _ := strings.Cut(down, " ")
		if down != "" && req.Method == method && strings.HasSuffix(req.URL.Path, suffix) {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		switch {
		case req.Method == http.MethodHead:
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/release_transaction"):
			// The documented shape: satoshi inputs, but BTC decimal strings for the payouts.
			_, _ = fmt.Fprintf(w, `{"status":"success","transaction":{"hex":%q,"in_amounts":[100000],"goes_to_buyer":%q,"goes_to_seller":"0.0"}}`, unsignedTx, goesToBuyer)
		case req.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"contract": contract})
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	in := ReleaseInput{Exchange: "hodlhodl", ContractID: "C1", Execution: map[string]any{"escrow_address": address}}
	releaseWith := func(client *hodlhodl.Client, source PeachRawTxFetcher) error {
		_, err := NewReleaser(nil, nil, client, nil, secrets).WithRawTxFetcher(source).Release(context.Background(), in)
		return err
	}
	signing := hodlhodl.NewClient(srv.URL, "key").WithSignatureKey("signature")
	release := func() error { return releaseWith(signing, fakeRawTxFetcher{hexByTxID: funding}) }

	contract.Status = hodlhodl.ContractPaid
	for _, down = range []string{"GET /contracts/C1", "GET /release_transaction"} {
		if err := release(); !errors.Is(err, releaseerr.NotSent) || errors.Is(err, releaseerr.Refused) {
			t.Fatalf("%s failed: err=%v, want NotSent without a refusal", down, err)
		}
	}
	down = ""
	if err := releaseWith(hodlhodl.NewClient(srv.URL, "key"), fakeRawTxFetcher{hexByTxID: funding}); !errors.Is(err, releaseerr.NotSent) {
		t.Fatalf("missing signature key: err=%v, want NotSent", err)
	}
	for name, source := range map[string]PeachRawTxFetcher{"node down": failingRawTxFetcher{}, "no node": nil} {
		if err := releaseWith(signing, source); !errors.Is(err, releaseerr.NotSent) || errors.Is(err, releaseerr.Refused) {
			t.Fatalf("%s: err=%v, want NotSent without a refusal", name, err)
		}
	}
	contract.Status = hodlhodl.ContractInProgress
	if err := release(); !errors.Is(err, ErrHodlHodlAwaitingBuyerPaid) || errors.Is(err, releaseerr.Refused) {
		t.Fatalf("buyer has not marked payment: err=%v", err)
	}
	contract.Status = hodlhodl.ContractDisputed
	if err := release(); !errors.Is(err, releaseerr.Refused) {
		t.Fatalf("dispute: err=%v, want Refused", err)
	}

	// A release that does not match the trade we funded needs an operator.
	contract.Status = hodlhodl.ContractPaid
	_, _, otherAddress := testHodlEscrow(t, 8)
	for name, recorded := range map[string]map[string]any{"another escrow": {"escrow_address": otherAddress}, "no recorded escrow": nil} {
		in.Execution = recorded
		if err := release(); !errors.Is(err, releaseerr.Refused) {
			t.Fatalf("%s: err=%v, want Refused", name, err)
		}
	}
	in.Execution = map[string]any{"escrow_address": address}
	for _, goesToBuyer = range []string{"0.00097000", "", "NaN"} {
		if err := release(); !errors.Is(err, releaseerr.Refused) {
			t.Fatalf("payout %q: err=%v, want Refused", goesToBuyer, err)
		}
	}
	goesToBuyer = "0.00098000"
	if submits != 0 {
		t.Fatalf("submitted %d releases before the boundary", submits)
	}
	down = "POST /release_transaction"
	if err := release(); err == nil || errors.Is(err, releaseerr.NotSent) || submits != 1 {
		t.Fatalf("failed submit: err=%v submits=%d, want an unmarked error", err, submits)
	}
}

// HodlHodl completes a contract and reports the released amount before it knows the
// transaction id (documented example). That is a payout. A contract that completed
// without releasing BTC to the buyer, as after a settled dispute, is not.
func TestHodlReleaseWithoutTransactionID(t *testing.T) {
	secrets, script, address := testHodlEscrow(t, 7)
	unsignedTx, funding := testHodlRelease(t, script, address)
	for _, tc := range []struct {
		name, released, txID string
		paid                 bool
	}{
		{"no id yet", "0.00100000", "", true},
		{"with id", "0.00100000", "payout", true},
		{"nothing released", "0.00000000", "", false},
		{"amount missing", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contract := hodlhodl.Contract{ID: "C1", YourRole: "seller", Status: hodlhodl.ContractPaid}
			contract.Escrow.Index, contract.Escrow.WitnessScript = 7, script
			submits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/release_transaction"):
					_, _ = fmt.Fprintf(w, `{"status":"success","transaction":{"hex":%q,"in_amounts":[100000],"goes_to_buyer":"0.00098000"}}`, unsignedTx)
					return
				case req.Method == http.MethodPost:
					submits++
					contract.Status = hodlhodl.ContractCompleted
					contract.Escrow.AmountReleased, contract.Escrow.ReleaseTransactionID = tc.released, tc.txID
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "contract": contract})
			}))
			defer srv.Close()
			r := NewReleaser(nil, nil, hodlhodl.NewClient(srv.URL, "key").WithSignatureKey("signature"), nil, secrets).
				WithRawTxFetcher(fakeRawTxFetcher{hexByTxID: funding})
			in := ReleaseInput{Exchange: "hodlhodl", ContractID: "C1", Execution: map[string]any{"escrow_address": address}}
			if got, err := r.ReconcileRelease(t.Context(), in); err == nil || got != nil {
				t.Fatalf("payout before the release: %+v", got)
			}
			// Submit, then look the same payout up, then release again after a restart.
			for step, call := range []func(context.Context, ReleaseInput) (*ReleaseResult, error){r.Release, r.ReconcileRelease, r.Release} {
				got, err := call(t.Context(), in)
				if (err == nil) != tc.paid || got.HasVerifiedPayout() != tc.paid || (tc.paid && got.ReleaseTxID != tc.txID) {
					t.Fatalf("step %d: result=%+v err=%v, want paid=%v", step, got, err, tc.paid)
				}
			}
			if submits != 1 {
				t.Fatalf("submitted %d times, want once", submits)
			}
		})
	}
}

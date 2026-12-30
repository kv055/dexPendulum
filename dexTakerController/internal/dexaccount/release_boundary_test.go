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

	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/bisq2"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl/escrow"
	"dexTakerController/internal/releaseerr"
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

func TestReleaseHodlHodlMarksOnlyFailuresBeforeSubmit(t *testing.T) {
	// The unsigned transaction from the BIP143 P2WPKH example.
	const unsignedTx = "0100000002fff7f7881a8099afa6940d42d1e7f6362bec38171ea3edf433541db4e4ad969f" +
		"0000000000eeffffffef51e1b804cc89d182d279655c3aa89e815b1b309fe287d9b2b55d57b90ec68a" +
		"0100000000ffffffff02202cb206000000001976a9148280b37df378db99f66f85c95a783a76ac7a6d59" +
		"88ac9093510d000000001976a9143bde42dbee7e4dbe6a21b2d50ce2f0167faa815988ac11000000"
	seed := []byte("hodlhodl-release-boundary-test-1")
	key, err := escrow.DeriveKey(seed, 7)
	if err != nil {
		t.Fatal(err)
	}
	pub := "21" + hex.EncodeToString(key.PubKey().SerializeCompressed())
	contract := hodlhodl.Contract{ID: "C1", YourRole: "seller"}
	contract.Escrow.Index = 7
	contract.Escrow.WitnessScript = "52" + pub + pub + "52ae"

	var (
		down    string // request that fails, as "METHOD /path-suffix"
		submits int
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
			_ = json.NewEncoder(w).Encode(map[string]any{"transaction": hodlhodl.ReleaseTransaction{Hex: unsignedTx, InAmounts: []int64{500, 600000000}, GoesToBuyer: 1}})
		case req.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"contract": contract})
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	secrets := HodlHodlEscrowConfig{EncryptedSeed: es1Seed(t, seed, "pw"), PaymentPassword: "pw"}
	release := func(client *hodlhodl.Client) error {
		_, err := NewReleaser(nil, nil, client, nil, secrets).Release(context.Background(), ReleaseInput{Exchange: "hodlhodl", ContractID: "C1"})
		return err
	}
	signing := hodlhodl.NewClient(srv.URL, "key").WithSignatureKey("signature")

	contract.Status = hodlhodl.ContractPaid
	for _, down = range []string{"GET /contracts/C1", "GET /release_transaction"} {
		if err := release(signing); !errors.Is(err, releaseerr.NotSent) || errors.Is(err, releaseerr.Refused) {
			t.Fatalf("%s failed: err=%v, want NotSent without a refusal", down, err)
		}
	}
	down = ""
	if err := release(hodlhodl.NewClient(srv.URL, "key")); !errors.Is(err, releaseerr.NotSent) {
		t.Fatalf("missing signature key: err=%v, want NotSent", err)
	}
	contract.Status = hodlhodl.ContractInProgress
	if err := release(signing); !errors.Is(err, ErrHodlHodlAwaitingBuyerPaid) || errors.Is(err, releaseerr.Refused) {
		t.Fatalf("buyer has not marked payment: err=%v", err)
	}
	contract.Status = hodlhodl.ContractDisputed
	if err := release(signing); !errors.Is(err, releaseerr.Refused) {
		t.Fatalf("dispute: err=%v, want Refused", err)
	}
	if submits != 0 {
		t.Fatalf("submitted %d releases before the boundary", submits)
	}
	contract.Status, down = hodlhodl.ContractPaid, "POST /release_transaction"
	if err := release(signing); err == nil || errors.Is(err, releaseerr.NotSent) || submits != 1 {
		t.Fatalf("failed submit: err=%v submits=%d, want an unmarked error", err, submits)
	}
}

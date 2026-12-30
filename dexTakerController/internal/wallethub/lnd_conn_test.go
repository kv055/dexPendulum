package lnd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"commons/apierror"

	"github.com/lightningnetwork/lnd/lnrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestGRPCTarget(t *testing.T) {
	for host, want := range map[string]string{
		"lnd:10009":               "lnd:10009",
		" 127.0.0.1:10010 ":       "127.0.0.1:10010",
		"[::1]:10009":             "[::1]:10009",
		"https://lnd:8080":        "lnd:10009", // docker-compose.yml
		"https://localhost:8080/": "localhost:10009",
		"HTTP://[::1]:8080":       "[::1]:10009",
		"https://lnd:10009":       "lnd:10009",

		"":                       "",
		"lnd":                    "",
		"lnd:8080":               "", // the REST port without a URL
		"lnd:0":                  "",
		"lnd:99999":              "",
		":10009":                 "",
		"https://lnd":            "",
		"https://lnd:443":        "",
		"https://lnd:9090":       "",
		"https://lnd:8080/v1":    "",
		"https://lnd/x:8080":     "",
		"https://u:p@lnd:8080":   "",
		"https://user@lnd:8080":  "",
		"dns:///lnd:10009":       "",
		"unix:///run/lnd.sock":   "",
		"lnd:10009,other:10009":  "",
		"https://lnd:8080?a=b:1": "",
	} {
		got, err := grpcTarget(host)
		if got != want || (want == "") != errors.Is(err, ErrInvalidHost) {
			t.Errorf("grpcTarget(%q) = %q, %v; want %q", host, got, err, want)
		}
	}
}

func TestCallsAreAuthenticatedAndVerifyTheCertificate(t *testing.T) {
	var got []string
	server := fakeServer{unary: func(ctx context.Context, _ string, _ any) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		got = md.Get("macaroon")
		return &lnrpc.WalletBalanceResponse{}, nil
	}}
	addr, certPath, _ := server.start(t)
	c, err := connect(addr, certPath)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.HealthCheck(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("before the macaroon exists: sent %v, err %v", got, err)
	}
	// LND creates the macaroon only after the wallet, on the same connection.
	c.macaroon.hex = "0a0b"
	if err := c.HealthCheck(t.Context()); err != nil || len(got) != 1 || got[0] != "0a0b" {
		t.Fatalf("macaroon metadata = %v, err %v", got, err)
	}
	if !c.macaroon.RequireTransportSecurity() {
		t.Fatal("macaroon may be sent without TLS")
	}

	// A certificate other than the trusted one must be refused.
	got = nil
	stranger, err := connect(addr, selfSignedCert(t))
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()
	stranger.macaroon.hex = "secret"
	if err := stranger.HealthCheck(t.Context()); err == nil || !strings.Contains(err.Error(), "certificate") || got != nil {
		t.Fatalf("untrusted certificate: err=%v, macaroon sent=%v", err, got)
	}
	if _, err := connect(addr, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("connected without a certificate file")
	}
}

// selfSignedCert writes a fresh certificate that no test server uses.
func selfSignedCert(t *testing.T) string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "other.cert")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLargeResponsesAreAccepted(t *testing.T) {
	c := fakeServer{unary: func(context.Context, string, any) (any, error) {
		// 16 MiB is above gRPC's default limit of 4 MiB.
		return &lnrpc.TransactionDetails{Transactions: []*lnrpc.Transaction{
			{RawTxHex: strings.Repeat("ab", 8<<20)},
			{TxHash: "found", Amount: -11, Label: "l", OutputDetails: []*lnrpc.OutputDetail{{Address: "a", Amount: 10}}},
		}}, nil
	}}.client(t)
	if id, found, err := c.FindLabeledSend(t.Context(), "a", 10, "l"); id != "found" || !found || err != nil {
		t.Fatalf("FindLabeledSend = %q, %v, %v", id, found, err)
	}
}

func TestUnreachableLNDFailsFastAndIsRecognised(t *testing.T) {
	addr, certPath, stop := fakeServer{}.start(t)
	stop()
	_, err := ProbeState(t.Context(), addr, certPath)
	if err == nil || !apierror.IsUnreachable(err) {
		t.Fatalf("stopped LND: %v; want an unreachable error", err)
	}
}

func TestLNDAPIErrorIsReadable(t *testing.T) {
	for detail, want := range map[string]string{
		"wallet locked, unlock it to enable full RPC access": "the LND wallet is locked",
		"cannot retrieve macaroon: cannot get macaroon":      "the macaroon was rejected",
		"permission denied":     "the macaroon was rejected",
		"something else failed": ": something else failed",
		"":                      "LND returned no details",
	} {
		err := callError("/lnrpc.Lightning/WalletBalance", status.Error(codes.Unknown, detail))
		var api *LNDAPIError
		if !errors.As(err, &api) || api.Code != codes.Unknown || api.Detail != detail || api.Method != "lnrpc.Lightning/WalletBalance" {
			t.Fatalf("callError(%q) = %#v", detail, err)
		}
		if got := err.Error(); !strings.Contains(got, want) || !strings.Contains(got, detail) || strings.Count(got, detail) > 1 && detail != "" {
			t.Errorf("Error() = %q, want it to contain %q and LND's text once", got, want)
		}
	}
}

func TestStateKeepsLNDsNames(t *testing.T) {
	c := fakeServer{unary: func(context.Context, string, any) (any, error) {
		return &lnrpc.GetStateResponse{State: lnrpc.WalletState_WAITING_TO_START}, nil
	}}.client(t)
	if state, err := c.getState(t.Context()); err != nil || state != "WAITING_TO_START" {
		t.Fatalf("state = %q, %v", state, err)
	}
}

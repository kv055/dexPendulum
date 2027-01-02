package lnd

import (
	"context"
	"encoding/pem"
	"net"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// fakeServer is an LND gRPC endpoint on a loopback TLS listener. Calls are
// dispatched by their short method name, e.g. "SendCoins". A call without a
// handler fails the test.
type fakeServer struct {
	unary  func(ctx context.Context, method string, req any) (any, error)
	stream func(method string, stream grpc.ServerStream) error
}

// start serves f and returns its address, certificate file and a stop function
// that drops every connection.
func (f fakeServer) start(t *testing.T) (addr, certPath string, stop func()) {
	t.Helper()
	certs := httptest.NewTLSServer(nil) // only for its ready-made loopback certificate
	defer certs.Close()
	certPath = filepath.Join(t.TempDir(), "tls.cert")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(
		grpc.Creds(credentials.NewServerTLSFromCert(&certs.TLS.Certificates[0])),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
			if f.unary == nil {
				t.Errorf("unexpected LND call %s", info.FullMethod)
				return nil, status.Error(codes.Unimplemented, "unexpected call")
			}
			return f.unary(ctx, path.Base(info.FullMethod), req)
		}),
		grpc.StreamInterceptor(func(_ any, stream grpc.ServerStream, info *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
			if f.stream == nil {
				t.Errorf("unexpected LND stream %s", info.FullMethod)
				return status.Error(codes.Unimplemented, "unexpected call")
			}
			return f.stream(path.Base(info.FullMethod), stream)
		}),
	)
	lnrpc.RegisterStateServer(server, lnrpc.UnimplementedStateServer{})
	lnrpc.RegisterWalletUnlockerServer(server, lnrpc.UnimplementedWalletUnlockerServer{})
	lnrpc.RegisterLightningServer(server, lnrpc.UnimplementedLightningServer{})
	walletrpc.RegisterWalletKitServer(server, walletrpc.UnimplementedWalletKitServer{})
	routerrpc.RegisterRouterServer(server, routerrpc.UnimplementedRouterServer{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String(), certPath, server.Stop
}

// client serves f and connects a Client to it through the production dialer.
func (f fakeServer) client(t *testing.T) *Client {
	t.Helper()
	addr, certPath, _ := f.start(t)
	c, err := connect(addr, certPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func unexpected(t *testing.T, method string) error {
	t.Helper()
	t.Errorf("unexpected LND call %s", method)
	return status.Error(codes.Unimplemented, "unexpected call")
}

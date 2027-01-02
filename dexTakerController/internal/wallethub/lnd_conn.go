package lnd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

const (
	lndRESTPort = "8080"
	lndGRPCPort = "10009"

	// rpcTimeout bounds every unary call, including payments. Running into it
	// leaves the outcome unknown; it does not cancel anything inside LND.
	rpcTimeout = 30 * time.Second

	// maxResponseBytes replaces gRPC's 4 MiB default, which the transaction
	// history of an active wallet exceeds.
	maxResponseBytes = 32 << 20
)

// ErrInvalidHost reports an LND_HOST that does not name one gRPC endpoint.
var ErrInvalidHost = errors.New("LND_HOST must be LND's gRPC host:port (e.g. lnd:10009) or its REST URL on port 8080 (e.g. https://lnd:8080), which maps to port 10009 on the same host")

// grpcTarget turns LND_HOST into LND's gRPC host:port. Deployments configured
// for the REST API (https://lnd:8080) keep working: same host, port 10009.
// Any other URL port could be a remapped listener of either kind, and a bare
// host:8080 names the REST port, so both are refused instead of guessed.
func grpcTarget(host string) (string, error) {
	addr := strings.TrimSpace(host)
	scheme, rest, isURL := strings.Cut(addr, "://")
	if isURL {
		if scheme = strings.ToLower(scheme); scheme != "https" && scheme != "http" {
			return "", ErrInvalidHost
		}
		addr = strings.TrimSuffix(rest, "/")
	}
	name, port, err := net.SplitHostPort(addr)
	if err != nil || name == "" || strings.ContainsAny(name, "/?#@ ") {
		return "", ErrInvalidHost
	}
	if isURL && port == lndRESTPort {
		port = lndGRPCPort
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 || port == lndRESTPort || (isURL && port != lndGRPCPort) {
		return "", ErrInvalidHost
	}
	return net.JoinHostPort(name, port), nil
}

// macaroonCredential authenticates every call. It is empty until LND has
// written the macaroon file, which happens only after the wallet exists.
type macaroonCredential struct{ hex string }

func (m *macaroonCredential) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if m.hex == "" {
		return nil, nil
	}
	return map[string]string{"macaroon": m.hex}, nil
}

// RequireTransportSecurity keeps the macaroon off unencrypted connections.
func (*macaroonCredential) RequireTransportSecurity() bool { return true }

// dial prepares a TLS connection that trusts only the certificate in
// tlsCertPath. It connects on first use. Calls fail immediately while LND is
// down and are never retried: a repeated payment, broadcast or channel open
// could spend twice.
func dial(host, tlsCertPath string, macaroon *macaroonCredential) (*grpc.ClientConn, error) {
	target, err := grpcTarget(host)
	if err != nil {
		return nil, err
	}
	creds, err := credentials.NewClientTLSFromFile(tlsCertPath, "")
	if err != nil {
		return nil, fmt.Errorf("reading LND TLS cert: %w", err)
	}
	// passthrough resolves the name on every dial, so a recreated LND
	// container with a new address is found at the next attempt.
	return grpc.NewClient("passthrough:///"+target,
		grpc.WithTransportCredentials(creds),
		grpc.WithPerRPCCredentials(macaroon),
		grpc.WithNoProxy(),
		grpc.WithDisableRetry(),
		grpc.WithDisableServiceConfig(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxResponseBytes)),
		grpc.WithUnaryInterceptor(unaryCall),
		// gRPC's default backoff grows to two minutes, far too long after an
		// LND restart.
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: time.Second, Multiplier: 1.5, Jitter: 0.2, MaxDelay: 3 * time.Second},
			MinConnectTimeout: 20 * time.Second,
		}),
		// Notice a dead peer. LND rejects pings on connections without calls,
		// so those stay off (the default).
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
	)
}

func unaryCall(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	return callError(method, invoke(ctx, method, req, reply, conn, opts...))
}

// callError separates the two outcomes callers must not confuse:
//
//   - LND answered with an error: *LNDAPIError carrying LND's message.
//   - No answer arrived: a net.Error that also matches context.DeadlineExceeded
//     or context.Canceled. LND may have executed the call, so a payment,
//     broadcast or channel open must be looked up, never treated as failed.
func callError(method string, err error) error {
	if err == nil {
		return nil
	}
	method = strings.TrimPrefix(method, "/")
	st := status.Convert(err)
	var cause error
	switch st.Code() {
	case codes.DeadlineExceeded:
		cause = context.DeadlineExceeded
	case codes.Canceled:
		cause = &net.OpError{Op: "rpc", Net: "tcp", Err: context.Canceled}
	case codes.Unavailable, codes.Internal:
		// Internal is how gRPC reports a stream that broke off.
		cause = &net.OpError{Op: "rpc", Net: "tcp", Err: errors.New(st.Message())}
	case codes.ResourceExhausted:
		// The response exceeded maxResponseBytes; asking again cannot help.
		cause = errors.New(st.Message())
	default:
		return newLNDAPIError(method, st)
	}
	return fmt.Errorf("no answer from LND (%s): %w", method, cause)
}

// streamError is callError for a stream read. A stream that ends before the
// expected update has no status of its own, so its outcome is unknown too.
func streamError(method string, err error) error {
	if errors.Is(err, io.EOF) {
		return fmt.Errorf("LND ended the stream early (%s): %w", method, err)
	}
	return callError(method, err)
}

// LNDAPIError is a call LND answered with an error. It renders as a readable
// sentence, with a remediation hint for well-known failures. LND's own message
// is kept in Detail and shown in brackets when it differs.
type LNDAPIError struct {
	Method  string // e.g. lnrpc.Lightning/SendCoins
	Code    codes.Code
	Message string // human-friendly description
	Detail  string // verbatim message from LND
}

func (e *LNDAPIError) Error() string {
	text := fmt.Sprintf("LND request failed (%s, %s): %s", e.Method, e.Code, e.Message)
	if e.Detail != "" && e.Detail != e.Message {
		text += fmt.Sprintf(" [LND said: %s]", e.Detail)
	}
	return text
}

func newLNDAPIError(method string, st *status.Status) *LNDAPIError {
	apiErr := &LNDAPIError{Method: method, Code: st.Code(), Detail: strings.TrimSpace(st.Message())}
	lower := strings.ToLower(apiErr.Detail)
	switch {
	case apiErr.Detail == "":
		apiErr.Message = "LND returned no details"
	case strings.Contains(lower, "wallet locked"):
		apiErr.Message = "the LND wallet is locked; unlock it to enable RPC access — check that the wallet password is configured so LND can auto-unlock after a restart"
	case strings.Contains(lower, "permission"), strings.Contains(lower, "macaroon"):
		apiErr.Message = "the macaroon was rejected; verify the configured macaroon grants the required permission"
	default:
		apiErr.Message = apiErr.Detail
	}
	return apiErr
}

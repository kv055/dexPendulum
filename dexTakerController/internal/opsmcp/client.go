// Package opsmcp is a read-only Model Context Protocol server that lets an
// operator's agent diagnose stuck or disputed trades. It never touches the
// database, venues or wallets directly: every tool is a GET against the taker
// controller's existing internal API, so the API's own validation and the
// X-Internal-Secret gate stay the single source of truth.
package opsmcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// OperatorName tags every request so the taker's logs show agent traffic.
	OperatorName = "mcp-agent"

	internalSecretHeader = "X-Internal-Secret"
	operatorHeader       = "X-Dashboard-Operator"

	defaultTimeout   = 30 * time.Second
	maxResponseBytes = 4 << 20
)

// errMethodNotAllowed is returned by the transport guard for any non-GET call.
var errMethodNotAllowed = errors.New("opsmcp: only GET requests are allowed")

// readOnlyTransport rejects every request that is not a GET. The client only
// ever issues GETs; this is defence in depth so a future tool cannot quietly
// add a write path without changing this file.
type readOnlyTransport struct{ next http.RoundTripper }

func (t readOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		return nil, fmt.Errorf("%w (got %s %s)", errMethodNotAllowed, r.Method, r.URL.Path)
	}
	return t.next.RoundTrip(r)
}

// Client calls the taker controller's internal API.
type Client struct {
	baseURL *url.URL
	secret  string
	http    *http.Client
}

// APIResponse is a raw API answer. Non-2xx answers are returned as data, not
// errors, because a 503 from /readyz is itself a diagnosis.
type APIResponse struct {
	StatusCode int
	Body       []byte
}

// OK reports a 2xx status.
func (r APIResponse) OK() bool { return r.StatusCode >= 200 && r.StatusCode < 300 }

// NewClient builds a GET-only client for baseURL.
func NewClient(baseURL, secret string, base http.RoundTripper) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid taker API URL %q", baseURL)
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &Client{
		baseURL: u,
		secret:  secret,
		http:    &http.Client{Timeout: defaultTimeout, Transport: readOnlyTransport{next: base}},
	}, nil
}

// Get fetches path (which must start with "/") with the given query.
func (c *Client) Get(ctx context.Context, path string, query url.Values) (APIResponse, error) {
	if !strings.HasPrefix(path, "/") {
		return APIResponse{}, fmt.Errorf("path must start with /: %q", path)
	}
	u := *c.baseURL
	u.Path = strings.TrimRight(u.Path, "/") + path
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return APIResponse{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(operatorHeader, OperatorName)
	if c.secret != "" {
		req.Header.Set(internalSecretHeader, c.secret)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return APIResponse{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return APIResponse{}, err
	}
	if len(body) > maxResponseBytes {
		return APIResponse{}, fmt.Errorf("response from %s exceeds %d bytes; narrow the query", path, maxResponseBytes)
	}
	return APIResponse{StatusCode: resp.StatusCode, Body: body}, nil
}

package takerproxy

import (
	"bytes"
	"commons/apierror"
	"commons/tracing"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

const (
	defaultTimeout   = 10 * time.Second
	handshakeTimeout = 10 * time.Second
)

var transport = tracing.Transport(http.DefaultTransport)

// Proxy forwards dashboard requests to an internal service. Of the browser's
// own headers only an explicit few are passed on, so a client can spoof
// neither the internal secret nor the operator identity.
type Proxy struct {
	BaseURL string
	// Timeout bounds one JSON request, including its response body.
	Timeout time.Duration
	// InternalSecret is sent as X-Internal-Secret on every forwarded request;
	// taker-controller rejects API/WS calls without it.
	InternalSecret string
}

// New creates a proxy for the service at baseURL.
func New(baseURL string) *Proxy {
	return &Proxy{BaseURL: baseURL, Timeout: defaultTimeout}
}

// WithInternalSecret sets the shared secret forwarded to taker-controller.
func (p *Proxy) WithInternalSecret(secret string) *Proxy {
	p.InternalSecret = secret
	return p
}

// ForwardJSON proxies a JSON request to the market-maker controller.
func (p *Proxy) ForwardJSON(w http.ResponseWriter, r *http.Request, path string) {
	p.forwardJSON(w, r, path, nil, p.Timeout)
}

// ForwardJSONWithTimeout proxies a JSON request with an explicit upstream
// timeout (for long-running tradeflow, wallet init, or channel operations).
func (p *Proxy) ForwardJSONWithTimeout(w http.ResponseWriter, r *http.Request, path string, timeout time.Duration) {
	p.forwardJSON(w, r, path, nil, timeout)
}

// ForwardJSONWithHeaders proxies like ForwardJSON and also sets the given
// server-side headers on the upstream request (e.g. the operator identity
// taken from the dashboard session).
func (p *Proxy) ForwardJSONWithHeaders(w http.ResponseWriter, r *http.Request, path string, extra http.Header) {
	p.forwardJSON(w, r, path, extra, p.Timeout)
}

func (p *Proxy) forwardJSON(w http.ResponseWriter, r *http.Request, path string, extra http.Header, timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	header := http.Header{"Accept": {"application/json"}}
	for _, key := range []string{"Content-Type", "Idempotency-Key"} {
		if value := strings.TrimSpace(r.Header.Get(key)); value != "" {
			header.Set(key, value)
		}
	}
	for key, values := range extra {
		header[http.CanonicalHeaderKey(key)] = values
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	p.forward(w, r.WithContext(ctx), path, header, translateResponse, func(w http.ResponseWriter, _ *http.Request, err error) {
		writeUnreachable(w, err, timeout)
	})
}

// ForwardWebSocket relays a same-origin WebSocket connection. The timeout
// covers the handshake only; the relay then runs until either side closes.
func (p *Proxy) ForwardWebSocket(w http.ResponseWriter, r *http.Request, path string) {
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || !strings.EqualFold(u.Host, r.Host) {
			writeProxyError(w, http.StatusForbidden, "forbidden_origin", "This live connection was opened from another website, so it was refused.", nil)
			return
		}
	}
	header := http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}}
	for key, values := range r.Header {
		if strings.HasPrefix(key, "Sec-Websocket-") {
			header[key] = values
		}
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	handshake := time.AfterFunc(handshakeTimeout, func() { cancel(context.DeadlineExceeded) })
	defer handshake.Stop()
	p.forward(w, r.WithContext(ctx), path, header, func(resp *http.Response) error {
		handshake.Stop()
		return translateResponse(resp)
	}, func(w http.ResponseWriter, _ *http.Request, err error) {
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		writeUnreachable(w, err, handshakeTimeout)
	})
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, path string, header http.Header, onResponse func(*http.Response) error, onError func(http.ResponseWriter, *http.Request, error)) {
	target, err := url.Parse(p.BaseURL)
	if err != nil {
		writeProxyError(w, http.StatusInternalServerError, "taker_controller_misconfigured", "The dashboard server's Taker Controller address (TAKER_CONTROLLER_API_URL) is invalid, so requests can't be forwarded. Fix it and restart dexMonitor.", err)
		return
	}
	if target, err = target.Parse(path); err != nil {
		writeProxyError(w, http.StatusInternalServerError, apierror.CodeInternal, "The dashboard server built an invalid Taker Controller request path. Report this with the technical details.", err)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeProxyError(w, http.StatusBadRequest, "invalid_request", "The request's query string couldn't be read. Reload the page and try again.", err)
		return
	}
	merged := target.Query()
	for key, values := range query {
		merged[key] = append(merged[key], values...)
	}
	target.RawQuery = merged.Encode()
	if p.InternalSecret != "" {
		header.Set("X-Internal-Secret", p.InternalSecret)
	}
	proxy := httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL, pr.Out.Host, pr.Out.Header = target, "", header
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				pr.Out.Body, pr.Out.ContentLength = nil, 0
			}
		},
		ModifyResponse: onResponse,
		ErrorHandler:   onError,
	}
	proxy.ServeHTTP(w, r)
}

// translateResponse hides an upstream 401 from the browser. The session was
// already checked by dexMonitor's gate before this proxy ran, so an upstream
// 401 means a service-to-service credential was rejected (missing or wrong
// X-Internal-Secret, or a route that wants a cookie this server-side call never
// carries). Passing that 401 on would make the SPA treat it as an expired login
// and show the login page. Report it as a gateway failure instead.
func translateResponse(resp *http.Response) error {
	if resp.StatusCode == http.StatusUnauthorized {
		body, err := json.Marshal(apierror.Body{
			Error: "The Taker Controller rejected the dashboard server's internal credentials, so this request couldn't be forwarded. Make sure INTERNAL_API_SECRET is the same for dexMonitor and the Taker Controller, then restart them.",
			Code:  "internal_auth_failed",
		})
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		resp.StatusCode, resp.Header = http.StatusBadGateway, http.Header{}
		resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	}
	if resp.Header.Get("Content-Type") == "" && resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Header.Set("Content-Type", "application/json")
	}
	return nil
}

// writeProxyError answers with the shared {"error","code","detail"} shape.
func writeProxyError(w http.ResponseWriter, status int, code, message string, cause error) {
	body := apierror.Body{Error: message, Code: code}
	if cause != nil {
		body.Detail = cause.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeUnreachable explains a Taker Controller that did not answer at all.
func writeUnreachable(w http.ResponseWriter, err error, timeout time.Duration) {
	if errors.Is(err, context.Canceled) {
		writeProxyError(w, 499, apierror.CodeCancelled, "The request was cancelled before the Taker Controller answered.", err)
		return
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		wait := "in time"
		if timeout > 0 {
			wait = "within " + timeout.String()
		}
		writeProxyError(w, http.StatusGatewayTimeout, apierror.CodeTimeout,
			"The Taker Controller didn't answer "+wait+". It may be busy (exchange or Tor calls can be slow) or restarting; try again in a moment.", err)
		return
	}
	writeProxyError(w, http.StatusBadGateway, "taker_controller_unreachable",
		"The Taker Controller isn't reachable right now (it may be restarting). Try again in a moment; if it stays down, check its container.", err)
}

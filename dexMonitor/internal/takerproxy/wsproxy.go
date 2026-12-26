package takerproxy

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// ForwardWebSocket relays a WebSocket connection to the market-maker controller. It
// dials taker-controller at the equivalent ws(s) URL (BaseURL's http scheme mapped
// to ws, with path + query carried through), upgrades the inbound browser request
// (enforcing same-origin via coder/websocket's default Accept policy), and pumps
// frames in both directions until either side closes.
func (p *Proxy) ForwardWebSocket(w http.ResponseWriter, r *http.Request, path string) {
	target, err := p.wsTargetURL(path, r.URL.RawQuery)
	if err != nil {
		http.Error(w, "taker controller websocket url is invalid", http.StatusInternalServerError)
		return
	}

	// Dial taker-controller first so a failure can still return a clean HTTP error
	// before we hijack the inbound connection.
	dialCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var dialOpts *websocket.DialOptions
	if p.InternalSecret != "" {
		dialOpts = &websocket.DialOptions{
			HTTPHeader: http.Header{"X-Internal-Secret": {p.InternalSecret}},
		}
	}
	upstream, resp, err := websocket.Dial(dialCtx, target, dialOpts)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		writeUnreachable(w, err, 0)
		return
	}
	defer upstream.CloseNow()
	upstream.SetReadLimit(16 << 20)

	// Accept enforces same-origin by default (request host is authorized;
	// missing Origin for non-browser clients is allowed; cross-origin rejected).
	client, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer client.CloseNow()
	client.SetReadLimit(16 << 20)

	pumpBidirectional(r.Context(), client, upstream)
}

func (p *Proxy) wsTargetURL(path, rawQuery string) (string, error) {
	baseURL, err := url.Parse(p.BaseURL)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(baseURL.Scheme) {
	case "https":
		baseURL.Scheme = "wss"
	default:
		baseURL.Scheme = "ws"
	}
	targetURL, err := baseURL.Parse(path)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(rawQuery) != "" {
		targetURL.RawQuery = rawQuery
	}
	return targetURL.String(), nil
}

// pumpBidirectional copies messages between the browser client and taker-controller
// upstream until either connection errors, then cancels the shared context and
// closes both connections.
func pumpBidirectional(parent context.Context, client, upstream *websocket.Conn) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			cancel()
			_ = client.CloseNow()
			_ = upstream.CloseNow()
		})
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyMessages(ctx, upstream, client)
		closeBoth()
	}()
	go func() {
		defer wg.Done()
		copyMessages(ctx, client, upstream)
		closeBoth()
	}()
	wg.Wait()
}

func copyMessages(ctx context.Context, dst, src *websocket.Conn) {
	for {
		messageType, payload, err := src.Read(ctx)
		if err != nil {
			return
		}
		if err := dst.Write(ctx, messageType, payload); err != nil {
			return
		}
	}
}

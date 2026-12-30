package pushpush

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ReleaseClient triggers BTC release on dexTakerController via the existing
// POST /api/webhooks/dex-release webhook (bearer-token auth, body {transaction_id}).
type ReleaseClient struct {
	url    string
	token  string
	client *http.Client
}

// NewReleaseClient creates a release client. A nil/empty url returns nil (release
// disabled, matching attempts will log a warning instead of erroring).
func NewReleaseClient(url, token string, client *http.Client) *ReleaseClient {
	url = strings.TrimSpace(url)
	if url == "" {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &ReleaseClient{url: url, token: token, client: client}
}

// Release posts the release webhook for txID. 200 (already_released) and 202 (accepted)
// are success; anything else is an error, which the neutral payment coordinator
// retries. It calls Release only after the atomic channel gate advances a transaction;
// the dexTakerController webhook is independently idempotent.
func (r *ReleaseClient) Release(ctx context.Context, txID uint) error {
	if r == nil {
		return fmt.Errorf("pushpush: release client not configured")
	}
	body, err := json.Marshal(map[string]uint{"transaction_id": txID})
	if err != nil {
		return fmt.Errorf("marshal release body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build release request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("send release request: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("dex-release webhook returned status %d: %s", resp.StatusCode, raw)
	}
	return nil
}

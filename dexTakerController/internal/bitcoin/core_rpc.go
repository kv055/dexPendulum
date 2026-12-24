package bitcoin

import (
	"bytes"
	"commons/apierror"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// CoreRPCClient checks the same Bitcoin Core RPC endpoint configured for LND.
type CoreRPCClient struct {
	endpoint string
	username string
	password string
	client   *http.Client
}

func NewCoreRPCClient(endpoint, username, password string) *CoreRPCClient {
	return &CoreRPCClient{
		endpoint: strings.TrimSpace(endpoint),
		username: username,
		password: password,
		client:   &http.Client{Timeout: 15 * time.Second},
	}
}

// Ping verifies that the configured Core RPC endpoint accepts authenticated
// requests. Bitcoin Core's ping RPC also asks its P2P peers to measure latency.
func (c *CoreRPCClient) Ping(ctx context.Context) error {
	if c == nil || c.endpoint == "" {
		return fmt.Errorf("bitcoin Core RPC endpoint is not configured")
	}
	if strings.TrimSpace(c.username) == "" || strings.TrimSpace(c.password) == "" {
		return fmt.Errorf("bitcoin Core RPC credentials are not configured")
	}

	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Method  string `json:"method"`
	}{JSONRPC: "1.0", ID: "lnd-health", Method: "ping"})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create Bitcoin Core ping request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(c.username, c.password)

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("bitcoin Core ping request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bitcoin Core ping: %w", apierror.FromResponse(resp, "Bitcoin Core"))
	}
	var payload struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return fmt.Errorf("decode Bitcoin Core ping response: %w", err)
	}
	if payload.Error != nil {
		return fmt.Errorf("bitcoin Core ping: %s", payload.Error.Message)
	}
	return nil
}

// GetRawTransaction queries Bitcoin Core's getrawtransaction(txid, true) RPC.
// Pruned nodes without txindex return RPC error -5 for unknown/pruned txs,
// which is mapped to found=false, err=nil so callers can fall back cleanly.
func (c *CoreRPCClient) GetRawTransaction(ctx context.Context, txid string) (rawHex string, confirmations int64, found bool, err error) {
	if c == nil || c.endpoint == "" || strings.TrimSpace(c.username) == "" || strings.TrimSpace(c.password) == "" {
		return "", 0, false, nil
	}
	txid = strings.ToLower(strings.TrimSpace(txid))
	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Params  []any  `json:"params"`
	}{
		JSONRPC: "1.0",
		ID:      "funding-proof",
		Method:  "getrawtransaction",
		Params:  []any{txid, true},
	})
	if err != nil {
		return "", 0, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", 0, false, fmt.Errorf("create Bitcoin Core getrawtransaction request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(c.username, c.password)

	resp, err := c.client.Do(req)
	if err != nil {
		return "", 0, false, fmt.Errorf("bitcoin Core getrawtransaction request: %w", err)
	}
	defer resp.Body.Close()

	var payload struct {
		Result *struct {
			Hex           string `json:"hex"`
			Confirmations int64  `json:"confirmations"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		if resp.StatusCode != http.StatusOK {
			return "", 0, false, fmt.Errorf("bitcoin Core getrawtransaction: HTTP %d", resp.StatusCode)
		}
		return "", 0, false, fmt.Errorf("decode Bitcoin Core getrawtransaction response: %w", err)
	}
	if payload.Error != nil {
		// -5 = RPC_INVALID_ADDRESS_OR_KEY (tx not in mempool or index / pruned).
		if payload.Error.Code == -5 {
			return "", 0, false, nil
		}
		return "", 0, false, fmt.Errorf("bitcoin Core getrawtransaction (%d): %s", payload.Error.Code, payload.Error.Message)
	}
	if payload.Result == nil || strings.TrimSpace(payload.Result.Hex) == "" {
		return "", 0, false, nil
	}
	return strings.TrimSpace(payload.Result.Hex), payload.Result.Confirmations, true, nil
}

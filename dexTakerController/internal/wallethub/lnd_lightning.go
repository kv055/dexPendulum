package lnd

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// ── types ─────────────────────────────────────────────────────────────────────

// OpenChannelRequest contains the LND fields for opening a Lightning channel.
type OpenChannelRequest struct {
	// NodePubkeyString is the hex-encoded remote node pubkey for POST /v1/channels.
	// LND's REST gateway expects node_pubkey as base64 bytes, whereas
	// node_pubkey_string accepts the hex string directly.
	NodePubkeyString string `json:"node_pubkey_string"`
	// LocalFundingAmount is the local funding amount value for the open channel request.
	LocalFundingAmount int64 `json:"local_funding_amount"`
	// PushSat records the relevant time for the open channel request.
	PushSat int64 `json:"push_sat"`
	// SatPerVbyte is the sat per vbyte value for the open channel request.
	SatPerVbyte int64 `json:"sat_per_vbyte,omitempty"`
	// TargetConf is the desired number of blocks for the funding transaction.
	// LND uses it when no explicit SatPerVbyte is supplied.
	TargetConf int64 `json:"target_conf,omitempty"`
	// Private reports whether the open channel request condition is true.
	Private bool `json:"private"`
}

// OpenChannelResponse contains the funding transaction returned by LND.
type OpenChannelResponse struct {
	// FundingTxid is the display-order hex funding txid.
	FundingTxid string `json:"funding_txid_str"`
	// FundingTxidBytes is the base64 wire-order txid returned by LND REST when
	// funding_txid_str is omitted.
	FundingTxidBytes string `json:"funding_txid_bytes,omitempty"`
	// OutputIndex identifies the funding output in the transaction.
	OutputIndex uint32 `json:"output_index"`
}

// CloseChannelResponse represents a close channel response.
type CloseChannelResponse struct {
	// ClosingTxid is the closing txid value for the close channel response.
	ClosingTxid string `json:"closing_txid"`
}

// Channel represents a channel.
type Channel struct {
	// Active reports whether the channel condition is true.
	Active bool `json:"active"`
	// RemotePubkey is the remote pubkey value for the channel.
	RemotePubkey string `json:"remote_pubkey"`
	// ChannelPoint is the channel point value for the channel.
	ChannelPoint string `json:"channel_point"`
	// Capacity is the capacity value for the channel.
	Capacity string `json:"capacity"`
	// LocalBalance is the local balance value for the channel.
	LocalBalance string `json:"local_balance"`
	// RemoteBalance is the remote balance value for the channel.
	RemoteBalance string `json:"remote_balance"`
	// CommitFee is the fee value reported for the channel.
	CommitFee string `json:"commit_fee"`
	// LocalChanReserveSat is locked by LND and must not be counted as spendable.
	LocalChanReserveSat string `json:"local_chan_reserve_sat"`
	// RemoteChanReserveSat is unavailable to receive until the peer's channel
	// reserve is satisfied, so it is excluded from usable inbound liquidity.
	RemoteChanReserveSat string `json:"remote_chan_reserve_sat"`
	// NumPendingHTLCs and PendingHTLCs describe amounts already committed to
	// in-flight payments.  They are excluded from usable liquidity.
	NumPendingHTLCs uint32        `json:"num_pending_htlcs"`
	PendingHTLCs    []PendingHTLC `json:"pending_htlcs"`
	// Private reports whether the channel condition is true.
	Private bool `json:"private"`
	// TotalSatoshisSent is the total satoshis sent value for the channel.
	TotalSatoshisSent string `json:"total_satoshis_sent"`
	// TotalSatoshisReceived is the total satoshis received value for the channel.
	TotalSatoshisReceived string `json:"total_satoshis_received"`
}

// PendingHTLC is an amount committed to an in-flight channel payment.
type PendingHTLC struct {
	Amount string `json:"amount"`
}

// ListChannelsResponse represents a list channels response.
type ListChannelsResponse struct {
	// Channels is the channels value for the list channels response.
	Channels []Channel `json:"channels"`
}

// PendingChannel represents a pending channel.
type PendingChannel struct {
	// RemoteNodePub is the remote node pub value for the pending channel.
	RemoteNodePub string `json:"remote_node_pub"`
	// ChannelPoint is the channel point value for the pending channel.
	ChannelPoint string `json:"channel_point"`
	// Capacity is the capacity value for the pending channel.
	Capacity string `json:"capacity"`
	// LocalBalance is the local balance value for the pending channel.
	LocalBalance string `json:"local_balance"`
	// RemoteBalance is the remote balance value for the pending channel.
	RemoteBalance string `json:"remote_balance"`
}

// PendingChannelsResponse represents a pending channels response.
type PendingChannelsResponse struct {
	// PendingOpenChannels is the pending open channels value for the pending channels response.
	PendingOpenChannels []struct {
		Channel PendingChannel `json:"channel"`
	} `json:"pending_open_channels"`
	// PendingClosingChannels is the pending closing channels value for the pending channels response.
	PendingClosingChannels []struct {
		Channel PendingChannel `json:"channel"`
	} `json:"pending_closing_channels"`
	// PendingForceClosingChannels is the pending force closing channels value for the pending channels response.
	PendingForceClosingChannels []struct {
		Channel PendingChannel `json:"channel"`
	} `json:"pending_force_closing_channels"`
}

// Invoice is the LND representation of a Lightning invoice.
type Invoice struct {
	// Memo carries a human-readable message for the invoice.
	Memo string `json:"memo"`
	// RHash is the rhash value for the invoice.
	RHash string `json:"r_hash"`
	// Value is the value value for the invoice.
	Value string `json:"value"`
	// ValueMsat is the amount in millisatoshis.
	ValueMsat string `json:"value_msat"`
	// Settled is the settled value for the invoice.
	Settled bool `json:"settled"`
	// CreationDate records the relevant time for the invoice.
	CreationDate string `json:"creation_date"`
	// SettleDate records the relevant time for the invoice.
	SettleDate string `json:"settle_date"`
	// PaymentRequest is the payment request value for the invoice.
	PaymentRequest string `json:"payment_request"`
	// Expiry is the expiry value for the invoice.
	Expiry string `json:"expiry"`
	// AmtPaidSat records the relevant time for the invoice.
	AmtPaidSat string `json:"amt_paid_sat"`
	// AmtPaidMsat is the amount in millisatoshis.
	AmtPaidMsat string `json:"amt_paid_msat"`
	// State is the state value for the invoice.
	State string `json:"state"` // OPEN, SETTLED, CANCELED, ACCEPTED
}

// ListInvoicesResponse represents a list invoices response.
type ListInvoicesResponse struct {
	// Invoices is the invoices value for the list invoices response.
	Invoices []Invoice `json:"invoices"`
}

// Payment represents a payment.
type Payment struct {
	// PaymentHash is the payment hash value for the payment.
	PaymentHash string `json:"payment_hash"`
	// ValueSat records the relevant time for the payment.
	ValueSat string `json:"value_sat"`
	// ValueMsat is the amount in millisatoshis.
	ValueMsat string `json:"value_msat"`
	// PaymentPreimage is the payment preimage value for the payment.
	PaymentPreimage string `json:"payment_preimage"`
	// Status is the current status of the payment.
	Status string `json:"status"` // UNKNOWN, IN_FLIGHT, SUCCEEDED, FAILED
	// FeeSat records the relevant time for the payment.
	FeeSat string `json:"fee_sat"`
	// CreationDate records the relevant time for the payment.
	CreationDate string `json:"creation_date"`
	// PaymentRequest is the payment request value for the payment.
	PaymentRequest string `json:"payment_request"`
}

// ListPaymentsResponse represents a list payments response.
type ListPaymentsResponse struct {
	// Payments is the payments value for the list payments response.
	Payments []Payment `json:"payments"`
}

// NodeInfoResponse represents a node info response.
type NodeInfoResponse struct {
	// Version is the running LND release.
	Version string `json:"version"`
	// IdentityPubkey is the identity pubkey value for the node info response.
	IdentityPubkey string `json:"identity_pubkey"`
	// Alias is the alias value for the node info response.
	Alias string `json:"alias"`
	// NumPeers is the count associated with the node info response.
	NumPeers uint32 `json:"num_peers"`
	// NumActiveChannels is the count associated with the node info response.
	NumActiveChannels uint32 `json:"num_active_channels"`
	// NumInactiveChannels is the count associated with the node info response.
	NumInactiveChannels uint32 `json:"num_inactive_channels"`
	// NumPendingChannels is the count associated with the node info response.
	NumPendingChannels uint32 `json:"num_pending_channels"`
	// SyncedToChain reports whether the node info response condition is true.
	SyncedToChain bool `json:"synced_to_chain"`
	// SyncedToGraph reports whether the node info response condition is true.
	SyncedToGraph bool `json:"synced_to_graph"`
	// BlockHeight is the block height value for the node info response.
	BlockHeight uint32 `json:"block_height"`
}

// ConnectPeerRequest represents a connect peer request.
type ConnectPeerRequest struct {
	// Addr is the wallet or peer address used by the connect peer request.
	Addr struct {
		Pubkey string `json:"pubkey"`
		Host   string `json:"host"`
	} `json:"addr"`
	// Perm is the perm value for the connect peer request.
	Perm bool `json:"perm"`
}

// ── node ──────────────────────────────────────────────────────────────────────

// NodeInfo returns info about your LND node.
func (c *Client) NodeInfo(ctx context.Context) (*NodeInfoResponse, error) {
	var resp NodeInfoResponse
	if err := c.get(ctx, "/v1/getinfo", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ConnectPeer connects to a Lightning peer.
// Required before opening a channel with them.
func (c *Client) ConnectPeer(ctx context.Context, pubkey, host string) error {
	req := ConnectPeerRequest{Perm: true}
	req.Addr.Pubkey = pubkey
	req.Addr.Host = host
	return c.post(ctx, "/v1/peers", req, nil)
}

// ── channels ──────────────────────────────────────────────────────────────────

// OpenChannel opens a channel with a peer.
// You must be connected to the peer first via ConnectPeer().
func (c *Client) OpenChannel(
	ctx context.Context,
	nodePubkey string,
	localFundingAmount, pushSat, satPerVbyte, targetConf int64,
	private bool,
) (*OpenChannelResponse, error) {
	req := OpenChannelRequest{
		NodePubkeyString:   strings.TrimSpace(nodePubkey),
		LocalFundingAmount: localFundingAmount,
		PushSat:            pushSat,
		SatPerVbyte:        satPerVbyte,
		TargetConf:         targetConf,
		Private:            private,
	}
	var resp OpenChannelResponse
	if err := c.post(ctx, "/v1/channels", req, &resp); err != nil {
		return nil, err
	}
	if strings.TrimSpace(resp.FundingTxid) == "" && strings.TrimSpace(resp.FundingTxidBytes) != "" {
		decoded, err := decodeLNDTxidBytes(resp.FundingTxidBytes)
		if err != nil {
			return nil, fmt.Errorf("decode funding_txid_bytes: %w", err)
		}
		resp.FundingTxid = decoded
	}
	return &resp, nil
}

// CloseChannel closes an existing channel.
// channelPoint is in the format "txid:output_index" from ListChannels().
// LND's DELETE /v1/channels/{txid}/{index} endpoint streams NDJSON updates
// until on-chain confirmation; we return as soon as the closing txid is
// broadcast (close_pending or chan_close) and close the stream.
func (c *Client) CloseChannel(
	ctx context.Context,
	channelPoint string,
	force bool,
	satPerVbyte int64,
) (*CloseChannelResponse, error) {
	if c == nil || c.httpClient == nil {
		return nil, fmt.Errorf("LND client is not configured")
	}
	txid, outputIndex, err := parseChannelPoint(channelPoint)
	if err != nil {
		return nil, err
	}

	path := fmt.Sprintf("/v1/channels/%s/%d?force=%t", txid, outputIndex, force)
	if satPerVbyte > 0 {
		path += fmt.Sprintf("&sat_per_vbyte=%d", satPerVbyte)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(c.host, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	if c.macaroon != "" {
		req.Header.Set("Grpc-Metadata-macaroon", c.macaroon)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return nil, newLNDAPIError(http.MethodDelete, path, resp.StatusCode, body)
	}

	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	for {
		var frame struct {
			ClosingTxid string `json:"closing_txid"`
			Result      *struct {
				ClosePending *struct {
					Txid string `json:"txid"`
				} `json:"close_pending"`
				ChanClose *struct {
					ClosingTxid string `json:"closing_txid"`
				} `json:"chan_close"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		if err := dec.Decode(&frame); err != nil {
			return nil, fmt.Errorf("read close channel stream: %w", err)
		}
		if len(frame.Error) > 0 && string(frame.Error) != "null" {
			return nil, newLNDAPIError(http.MethodDelete, path, resp.StatusCode, frame.Error)
		}
		if frame.Result != nil {
			if frame.Result.ClosePending != nil && strings.TrimSpace(frame.Result.ClosePending.Txid) != "" {
				txHex, err := decodeLNDTxidBytes(frame.Result.ClosePending.Txid)
				if err != nil {
					return nil, fmt.Errorf("decode close_pending txid: %w", err)
				}
				return &CloseChannelResponse{ClosingTxid: txHex}, nil
			}
			if frame.Result.ChanClose != nil && strings.TrimSpace(frame.Result.ChanClose.ClosingTxid) != "" {
				txHex, err := decodeLNDTxidBytes(frame.Result.ChanClose.ClosingTxid)
				if err != nil {
					return nil, fmt.Errorf("decode chan_close txid: %w", err)
				}
				return &CloseChannelResponse{ClosingTxid: txHex}, nil
			}
		}
		if strings.TrimSpace(frame.ClosingTxid) != "" {
			txHex, err := decodeLNDTxidBytes(frame.ClosingTxid)
			if err != nil {
				return &CloseChannelResponse{ClosingTxid: strings.TrimSpace(frame.ClosingTxid)}, nil
			}
			return &CloseChannelResponse{ClosingTxid: txHex}, nil
		}
	}
}

// ListChannels returns all open channels.
func (c *Client) ListChannels(ctx context.Context) ([]Channel, error) {
	var resp ListChannelsResponse
	if err := c.get(ctx, "/v1/channels", &resp); err != nil {
		return nil, err
	}
	return resp.Channels, nil
}

// ListPendingChannels returns channels that are pending open or close.
func (c *Client) ListPendingChannels(ctx context.Context) (*PendingChannelsResponse, error) {
	var resp PendingChannelsResponse
	if err := c.get(ctx, "/v1/channels/pending", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ── invoices ──────────────────────────────────────────────────────────────────

// GetInvoice returns a single invoice by its r_hash.
func (c *Client) GetInvoice(ctx context.Context, rHash string) (*Invoice, error) {
	var resp Invoice
	if err := c.get(ctx, "/v1/invoice/"+rHash, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListInvoices returns all invoices.
// Set pendingOnly=true to only return unpaid invoices.
func (c *Client) ListInvoices(
	ctx context.Context,
	pendingOnly bool,
) ([]Invoice, error) {
	path := fmt.Sprintf("/v1/invoices?pending_only=%t", pendingOnly)
	var resp ListInvoicesResponse
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Invoices, nil
}

// ── payments ──────────────────────────────────────────────────────────────────

// ListPayments returns all outgoing Lightning payments.
// Set includeIncomplete=true to also return in-flight or failed payments.
func (c *Client) ListPayments(
	ctx context.Context,
	includeIncomplete bool,
) ([]Payment, error) {
	path := fmt.Sprintf("/v1/payments?include_incomplete=%t", includeIncomplete)
	var resp ListPaymentsResponse
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Payments, nil
}

// ── helpers ───────────────────────────────────────────────────────────────────

func parseChannelPoint(channelPoint string) (string, int, error) {
	parts := strings.Split(strings.TrimSpace(channelPoint), ":")
	if len(parts) != 2 {
		return "", 0, fmt.Errorf("invalid channel point %q, expected txid:index", channelPoint)
	}
	txid := strings.TrimSpace(parts[0])
	if txid == "" || strings.ContainsAny(txid, "/? \t\r\n") {
		return "", 0, fmt.Errorf("invalid channel point %q, expected txid:index", channelPoint)
	}
	outputIndex, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || outputIndex < 0 {
		return "", 0, fmt.Errorf("invalid channel point %q, expected txid:index", channelPoint)
	}
	return txid, outputIndex, nil
}

// decodeLNDTxidBytes converts LND's base64 little-endian 32-byte txid into
// standard big-endian display hex (or passes through an existing 64-char hex txid).
func decodeLNDTxidBytes(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) == 64 {
		if _, err := hex.DecodeString(raw); err == nil {
			return strings.ToLower(raw), nil
		}
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", err
	}
	if len(b) != 32 {
		return "", fmt.Errorf("expected 32-byte txid, got %d bytes", len(b))
	}
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return hex.EncodeToString(b), nil
}

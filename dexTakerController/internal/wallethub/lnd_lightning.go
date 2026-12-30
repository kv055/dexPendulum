package lnd

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/lnrpc"
)

// LND messages used by callers. Amounts are satoshis.
type (
	// NodeInfoResponse describes the local node.
	NodeInfoResponse = lnrpc.GetInfoResponse
	// Channel is an open channel.
	Channel = lnrpc.Channel
	// PendingHTLC is an amount committed to an in-flight channel payment.
	PendingHTLC = lnrpc.HTLC
	// PendingChannelsResponse lists channels that are opening or closing.
	PendingChannelsResponse = lnrpc.PendingChannelsResponse
)

// OpenChannelResponse contains the funding transaction returned by LND.
type OpenChannelResponse struct {
	// FundingTxid is the display-order hex funding txid.
	FundingTxid string
	// OutputIndex identifies the funding output in the transaction.
	OutputIndex uint32
}

// CloseChannelResponse contains the broadcast closing transaction.
type CloseChannelResponse struct {
	// ClosingTxid is the display-order hex closing txid.
	ClosingTxid string
}

// NodeInfo returns info about your LND node.
func (c *Client) NodeInfo(ctx context.Context) (*NodeInfoResponse, error) {
	return c.node.GetInfo(ctx, &lnrpc.GetInfoRequest{})
}

// ConnectPeer connects to a Lightning peer.
// Required before opening a channel with them.
func (c *Client) ConnectPeer(ctx context.Context, pubkey, host string) error {
	_, err := c.node.ConnectPeer(ctx, &lnrpc.ConnectPeerRequest{
		Addr: &lnrpc.LightningAddress{Pubkey: pubkey, Host: host},
		Perm: true,
	})
	return err
}

// OpenChannel opens a channel with a peer.
// You must be connected to the peer first via ConnectPeer().
func (c *Client) OpenChannel(
	ctx context.Context,
	nodePubkey string,
	localFundingAmount, pushSat, satPerVbyte, targetConf int64,
	private bool,
) (*OpenChannelResponse, error) {
	// LND's fields are narrower or unsigned; a silent conversion could turn an
	// invalid value into a huge fee.
	if satPerVbyte < 0 || targetConf < 0 || targetConf > math.MaxInt32 {
		return nil, fmt.Errorf("invalid channel funding fee: sat_per_vbyte=%d target_conf=%d", satPerVbyte, targetConf)
	}
	point, err := c.node.OpenChannelSync(ctx, &lnrpc.OpenChannelRequest{
		NodePubkeyString:   strings.TrimSpace(nodePubkey),
		LocalFundingAmount: localFundingAmount,
		PushSat:            pushSat,
		SatPerVbyte:        uint64(satPerVbyte),
		TargetConf:         int32(targetConf),
		Private:            private,
	})
	if err != nil {
		return nil, err
	}
	resp := &OpenChannelResponse{OutputIndex: point.OutputIndex}
	if point.FundingTxid != nil {
		txid, err := lnrpc.GetChanPointFundingTxid(point)
		if err != nil {
			return nil, fmt.Errorf("decode funding txid: %w", err)
		}
		resp.FundingTxid = txid.String()
	}
	return resp, nil
}

// CloseChannel closes an existing channel.
// channelPoint is in the format "txid:output_index" from ListChannels().
// LND streams updates until on-chain confirmation; we return as soon as the
// closing transaction is broadcast and cancel the stream.
func (c *Client) CloseChannel(
	ctx context.Context,
	channelPoint string,
	force bool,
	satPerVbyte int64,
) (*CloseChannelResponse, error) {
	if c == nil || c.conn == nil {
		return nil, fmt.Errorf("LND client is not configured")
	}
	outpoint, err := wire.NewOutPointFromString(strings.TrimSpace(channelPoint))
	if err != nil {
		return nil, fmt.Errorf("invalid channel point %q: %w", channelPoint, err)
	}

	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	const method = "lnrpc.Lightning/CloseChannel"
	stream, err := c.node.CloseChannel(ctx, &lnrpc.CloseChannelRequest{
		ChannelPoint: &lnrpc.ChannelPoint{
			FundingTxid: &lnrpc.ChannelPoint_FundingTxidBytes{FundingTxidBytes: outpoint.Hash[:]},
			OutputIndex: outpoint.Index,
		},
		Force:       force,
		SatPerVbyte: uint64(max(satPerVbyte, 0)),
	})
	if err != nil {
		return nil, callError(method, err)
	}
	for {
		update, err := stream.Recv()
		if err != nil {
			return nil, streamError(method, err)
		}
		raw := update.GetClosePending().GetTxid()
		if len(raw) == 0 {
			raw = update.GetChanClose().GetClosingTxid()
		}
		if len(raw) == 0 {
			continue
		}
		txid, err := chainhash.NewHash(raw)
		if err != nil {
			return nil, fmt.Errorf("decode closing txid: %w", err)
		}
		return &CloseChannelResponse{ClosingTxid: txid.String()}, nil
	}
}

// ListChannels returns all open channels.
func (c *Client) ListChannels(ctx context.Context) ([]*Channel, error) {
	resp, err := c.node.ListChannels(ctx, &lnrpc.ListChannelsRequest{})
	if err != nil {
		return nil, err
	}
	return resp.Channels, nil
}

// ListPendingChannels returns channels that are pending open or close.
func (c *Client) ListPendingChannels(ctx context.Context) (*PendingChannelsResponse, error) {
	return c.node.PendingChannels(ctx, &lnrpc.PendingChannelsRequest{})
}

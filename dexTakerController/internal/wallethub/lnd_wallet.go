package lnd

import (
	"context"
	"fmt"
	"strings"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
)

type (
	// Peer is a connected Lightning peer.
	Peer = lnrpc.Peer
	// WalletAddressProperty is an on-chain address known to the LND wallet.
	WalletAddressProperty = walletrpc.AddressProperty
	// GraphNode is public node metadata from the Lightning graph.
	GraphNode = lnrpc.NodeInfo
)

// ListPeers returns currently connected Lightning peers.
func (c *Client) ListPeers(ctx context.Context) ([]*Peer, error) {
	resp, err := c.node.ListPeers(ctx, &lnrpc.ListPeersRequest{})
	if err != nil {
		return nil, err
	}
	return resp.Peers, nil
}

// ListWalletAddresses returns on-chain addresses known to the LND wallet.
func (c *Client) ListWalletAddresses(ctx context.Context) ([]*WalletAddressProperty, error) {
	resp, err := c.wallet.ListAddresses(ctx, &walletrpc.ListAddressesRequest{})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var out []*WalletAddressProperty
	for _, account := range resp.AccountWithAddresses {
		for _, addr := range account.Addresses {
			if addr.Address == "" {
				continue
			}
			if _, ok := seen[addr.Address]; ok {
				continue
			}
			seen[addr.Address] = struct{}{}
			out = append(out, addr)
		}
	}
	return out, nil
}

// GraphNode looks up a node in the Lightning graph by pubkey.
func (c *Client) GraphNode(ctx context.Context, pubKey string) (*GraphNode, error) {
	pubKey = strings.TrimSpace(pubKey)
	if pubKey == "" {
		return nil, fmt.Errorf("graph node pubkey is required")
	}
	return c.node.GetNodeInfo(ctx, &lnrpc.NodeInfoRequest{PubKey: pubKey})
}

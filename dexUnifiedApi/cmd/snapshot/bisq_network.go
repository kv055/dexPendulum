package main

import (
	"context"
	"log/slog"
	"time"

	bisqgrpc "dexunifiedapi/bisq_grpc/go"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// venueNetworkStatus is a venue daemon's own view of its network connectivity,
// recorded once per run under exchanges.<venue>.network in snapshot_log. A
// "complete" offer fetch only proves the daemon's API answered; these fields
// show whether the daemon is actually connected to the venue's P2P network and
// still receiving data, which is what keeps its offer book current.
type venueNetworkStatus struct {
	P2PPeers            int32 `json:"p2p_peers"`
	P2PBootstrapped     bool  `json:"p2p_bootstrapped"`
	P2PLastMessageAgeMS int64 `json:"p2p_last_message_age_ms"` // -1: no connected peer has sent data
	BTCPeers            int32 `json:"btc_peers"`
	BTCChainHeight      int32 `json:"btc_chain_height"`
	BTCChainSynced      bool  `json:"btc_chain_synced"`
	DAOInSync           bool  `json:"dao_state_ready_and_in_sync"`
}

const bisqNetworkStatusTimeout = 10 * time.Second

// fetchBisqNetworkStatus asks the Bisq v1 daemon for its network connectivity
// (Wallets.GetNetworkStatus, added by bisq-patches/wallets-network-status.patch).
// It returns nil when the daemon is unreachable or predates the patch; the
// venue's fetch status already records an unreachable daemon.
func fetchBisqNetworkStatus(ctx context.Context) *venueNetworkStatus {
	conn, err := grpc.NewClient(bisqGRPCHost,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(bisqCreds{password: bisqAPIPassword}),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
	)
	if err != nil {
		slog.WarnContext(ctx, "bisq network status: client setup failed", "exchange", "bisq", "error", err)
		return nil
	}
	defer conn.Close()
	return queryBisqNetworkStatus(ctx, bisqgrpc.NewWalletsClient(conn))
}

func queryBisqNetworkStatus(ctx context.Context, client bisqgrpc.WalletsClient) *venueNetworkStatus {
	ctx, cancel := context.WithTimeout(ctx, bisqNetworkStatusTimeout)
	defer cancel()
	reply, err := client.GetNetworkStatus(ctx, &bisqgrpc.GetNetworkStatusRequest{})
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			slog.InfoContext(ctx, "bisq network status: daemon predates the GetNetworkStatus patch", "exchange", "bisq")
		} else {
			slog.WarnContext(ctx, "bisq network status: request failed", "exchange", "bisq", "error", err)
		}
		return nil
	}
	ns := &venueNetworkStatus{
		P2PPeers:            reply.GetP2PPeers(),
		P2PBootstrapped:     reply.GetP2PBootstrapped(),
		P2PLastMessageAgeMS: reply.GetP2PLastMessageAgeMs(),
		BTCPeers:            reply.GetBtcPeers(),
		BTCChainHeight:      reply.GetBtcChainHeight(),
		BTCChainSynced:      reply.GetBtcChainSynced(),
		DAOInSync:           reply.GetDaoStateReadyAndInSync(),
	}
	slog.InfoContext(ctx, "bisq network status",
		"exchange", "bisq",
		"p2p_peers", ns.P2PPeers,
		"p2p_bootstrapped", ns.P2PBootstrapped,
		"p2p_last_message_age_ms", ns.P2PLastMessageAgeMS,
		"btc_peers", ns.BTCPeers,
		"btc_chain_height", ns.BTCChainHeight,
		"btc_chain_synced", ns.BTCChainSynced,
		"dao_state_ready_and_in_sync", ns.DAOInSync)
	return ns
}

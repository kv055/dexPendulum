package bisq

import (
	"context"
	"net"
	"strings"
	"testing"

	"commons/bisqpb"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type fakeWallets struct {
	bisqpb.UnimplementedWalletsServer
	status *bisqpb.GetNetworkStatusReply
}

func (f *fakeWallets) GetNetworkStatus(context.Context, *bisqpb.GetNetworkStatusRequest) (*bisqpb.GetNetworkStatusReply, error) {
	return f.status, nil
}

func TestRequireNetworkReady(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	daemon := &fakeWallets{}
	srv := grpc.NewServer()
	bisqpb.RegisterWalletsServer(srv, daemon)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	client := NewClient(lis.Addr().String(), "pw")

	healthy := &bisqpb.GetNetworkStatusReply{
		P2PPeers: 8, P2PBootstrapped: true, P2PLastMessageAgeMs: 5000,
		BtcPeers: 6, BtcChainHeight: 900000, BtcChainSynced: true, DaoStateReadyAndInSync: true,
	}
	for name, tc := range map[string]struct {
		change  func(*bisqpb.GetNetworkStatusReply)
		wantErr string
	}{
		"healthy":           {func(*bisqpb.GetNetworkStatusReply) {}, ""},
		"not bootstrapped":  {func(s *bisqpb.GetNetworkStatusReply) { s.P2PBootstrapped = false }, "not P2P bootstrapped"},
		"no P2P peers":      {func(s *bisqpb.GetNetworkStatusReply) { s.P2PPeers = 0 }, "0 P2P peers"},
		"stale P2P network": {func(s *bisqpb.GetNetworkStatusReply) { s.P2PLastMessageAgeMs = 1_000_000 }, "stale"},
		"BTC not synced":    {func(s *bisqpb.GetNetworkStatusReply) { s.BtcChainSynced = false }, "not synced"},
		"DAO not synced":    {func(s *bisqpb.GetNetworkStatusReply) { s.DaoStateReadyAndInSync = false }, "DAO"},
	} {
		t.Run(name, func(t *testing.T) {
			daemon.status = proto.CloneOf(healthy)
			tc.change(daemon.status)
			err := client.RequireNetworkReady(context.Background())
			if tc.wantErr == "" && err != nil {
				t.Fatalf("healthy daemon rejected: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestFiatAmountFromVolumeAsLong(t *testing.T) {
	if got := FiatAmountFromVolumeAsLong(5_000_000); got != 500 {
		t.Fatalf("fiat amount = %v, want 500", got)
	}
}

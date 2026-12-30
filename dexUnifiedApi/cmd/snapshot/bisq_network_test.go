package main

import (
	"context"
	"encoding/json"
	"testing"

	"commons/bisqpb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeWalletsClient struct {
	bisqpb.WalletsClient // the snapshot only calls GetNetworkStatus

	reply *bisqpb.GetNetworkStatusReply
	err   error
}

func (f fakeWalletsClient) GetNetworkStatus(context.Context, *bisqpb.GetNetworkStatusRequest, ...grpc.CallOption) (*bisqpb.GetNetworkStatusReply, error) {
	return f.reply, f.err
}

func TestQueryBisqNetworkStatusMapsReply(t *testing.T) {
	got := queryBisqNetworkStatus(context.Background(), fakeWalletsClient{reply: &bisqpb.GetNetworkStatusReply{
		P2PPeers:               9,
		P2PBootstrapped:        true,
		P2PLastMessageAgeMs:    4200,
		BtcPeers:               7,
		BtcChainHeight:         925000,
		BtcChainSynced:         true,
		DaoStateReadyAndInSync: true,
	}})
	want := &venueNetworkStatus{P2PPeers: 9, P2PBootstrapped: true, P2PLastMessageAgeMS: 4200,
		BTCPeers: 7, BTCChainHeight: 925000, BTCChainSynced: true, DAOInSync: true}
	if got == nil || *got != *want {
		t.Fatalf("queryBisqNetworkStatus = %+v, want %+v", got, want)
	}
}

// A daemon built without bisq-patches/wallets-network-status.patch answers
// UNIMPLEMENTED; the run must carry on without a network report.
func TestQueryBisqNetworkStatusWithoutPatchOrDaemon(t *testing.T) {
	for _, err := range []error{
		status.Error(codes.Unimplemented, "unknown method GetNetworkStatus"),
		status.Error(codes.Unavailable, "connection refused"),
	} {
		if got := queryBisqNetworkStatus(context.Background(), fakeWalletsClient{err: err}); got != nil {
			t.Fatalf("queryBisqNetworkStatus(%v) = %+v, want nil", err, got)
		}
	}
}

func TestSnapshotLogPayloadCarriesVenueNetwork(t *testing.T) {
	exchangeData := make(exchangeSnapshotData)
	recordFetchResult(exchangeData, "bisq", &fetchResult{Offers: []offer{{OfferID: "b1"}}, Status: fetchStatusComplete})
	recordFetchResult(exchangeData, "bisq2", &fetchResult{Offers: []offer{{OfferID: "c1"}}, Status: fetchStatusComplete})

	payload, _, err := buildSnapshotLogPayload(exchangeData, nil, newFetchTimings(), snapshotLogDetail{
		Network: map[string]*venueNetworkStatus{
			"bisq":  {P2PPeers: 9, P2PBootstrapped: true, P2PLastMessageAgeMS: 4200, BTCPeers: 7},
			"bisq2": nil, // no report this run: no key, not a zero-peer object
		},
	})
	if err != nil {
		t.Fatalf("buildSnapshotLogPayload: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	var bisq struct {
		Count   int                 `json:"count"`
		Network *venueNetworkStatus `json:"network"`
	}
	if err := json.Unmarshal(decoded["bisq"], &bisq); err != nil {
		t.Fatalf("bisq entry: %v", err)
	}
	if bisq.Count != 1 || bisq.Network == nil || bisq.Network.P2PPeers != 9 || bisq.Network.P2PLastMessageAgeMS != 4200 {
		t.Fatalf("bisq entry = %+v (network %+v), want count 1 with the network report", bisq, bisq.Network)
	}
	var bisq2 map[string]json.RawMessage
	if err := json.Unmarshal(decoded["bisq2"], &bisq2); err != nil {
		t.Fatalf("bisq2 entry: %v", err)
	}
	if _, ok := bisq2["network"]; ok {
		t.Fatal("bisq2 has a network key although it reported nothing")
	}
}

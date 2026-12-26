package dbmetrics

import (
	"reflect"
	"testing"

	"commons/mmcapabilities"
)

func TestFetchStatusStates(t *testing.T) {
	cases := []struct {
		name   string
		status string
		want   []labeledVal
	}{
		{"complete", "complete", []labeledVal{
			{l1: "robosats", l2: "complete", value: 1},
			{l1: "robosats", l2: "incomplete", value: 0},
			{l1: "robosats", l2: "failed", value: 0},
		}},
		{"incomplete", "incomplete", []labeledVal{
			{l1: "robosats", l2: "complete", value: 0},
			{l1: "robosats", l2: "incomplete", value: 1},
			{l1: "robosats", l2: "failed", value: 0},
		}},
		{"failed", "failed", []labeledVal{
			{l1: "robosats", l2: "complete", value: 0},
			{l1: "robosats", l2: "incomplete", value: 0},
			{l1: "robosats", l2: "failed", value: 1},
		}},
		{"missing status emits nothing", "", nil},
		{"unknown status emits nothing", "offline", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := fetchStatusStates("robosats", tc.status)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("fetchStatusStates(%q) = %+v, want %+v", tc.status, got, tc.want)
			}
		})
	}
}

func TestParseVenueNetwork(t *testing.T) {
	if _, ok := parseVenueNetwork("bisq", nil); ok {
		t.Fatal("NULL network object must not yield a report")
	}
	if _, ok := parseVenueNetwork("bisq", []byte(`{not json`)); ok {
		t.Fatal("malformed network object must not yield a report")
	}
	n, ok := parseVenueNetwork("bisq", []byte(`{"p2p_peers":9,"p2p_bootstrapped":true,"p2p_last_message_age_ms":4200,
		"btc_peers":7,"btc_chain_height":925000,"btc_chain_synced":true,"dao_state_ready_and_in_sync":false}`))
	want := venueNetwork{exchange: "bisq", P2PPeers: 9, P2PBootstrapped: true, P2PLastMessageAgeMS: 4200,
		BTCPeers: 7, BTCChainSynced: true, DAOInSync: false}
	if !ok || n != want {
		t.Fatalf("parseVenueNetwork = %+v, %v; want %+v", n, ok, want)
	}
	// A report without the age field keeps the "no data yet" sentinel, so the
	// age gauge stays absent instead of claiming a fresh message (age 0).
	n, ok = parseVenueNetwork("bisq", []byte(`{"p2p_peers":0}`))
	if !ok || n.P2PLastMessageAgeMS != -1 {
		t.Fatalf("missing age = %d (ok %v), want -1", n.P2PLastMessageAgeMS, ok)
	}
}

func TestCapabilityBlock(t *testing.T) {
	leg := mmcapabilities.LegState{Supported: true, Blockers: []mmcapabilities.Blocker{{Code: mmcapabilities.BlockMissingPermission}}}
	if value, _ := capabilityBlock(leg); value != 0 {
		t.Fatal("disabled hedge alerted")
	}
	leg.PolicyEnabled = true
	if value, reason := capabilityBlock(leg); value != 1 || reason != mmcapabilities.BlockMissingPermission {
		t.Fatal("missing permission not reported")
	}
	leg.Blockers[0].Code = mmcapabilities.BlockStale
	if _, reason := capabilityBlock(leg); reason != mmcapabilities.BlockStale {
		t.Fatal("stale check mislabeled")
	}
	leg.Available = true
	if value, _ := capabilityBlock(leg); value != 0 {
		t.Fatal("available leg alerted")
	}
}

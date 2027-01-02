package tradecost

import (
	"testing"
	"time"

	"commons/nostrreq"
)

func mostroInfo(fee, network string, createdAt time.Time) nostrreq.Event {
	return nostrreq.Event{CreatedAt: createdAt.Unix(), Tags: [][]string{{"y", "mostro"}, {"lnd_networks", network}, {"fee", fee}}}
}

func TestParseMostroInfoFeeReturnsHalfOfHighestLiveFee(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-5 * time.Minute)
	fee, ok := parseMostroInfoFee([]nostrreq.Event{
		mostroInfo("0", "mainnet", fresh),
		mostroInfo("0.006", "mainnet", fresh),
		mostroInfo("0.004", "mainnet", fresh),
		// Nodes the taker would refuse to trade with.
		mostroInfo("0.99", "mainnet", fresh),
		mostroInfo("0.03", "mainnet", now.Add(-30*24*time.Hour)),
		mostroInfo("0.03", "mainnet", now.Add(24*time.Hour)),
		mostroInfo("0.03", "testnet", fresh),
		mostroInfo("-0.01", "mainnet", fresh),
		mostroInfo("NaN", "mainnet", fresh),
		mostroInfo("nope", "mainnet", fresh),
	}, now)
	if !ok || fee != 0.003 {
		t.Fatalf("parseMostroInfoFee = (%v, %v), want 0.003", fee, ok)
	}
}

func TestParseMostroInfoFeeAcceptsZeroFeeNodes(t *testing.T) {
	now := time.Now()
	if fee, ok := parseMostroInfoFee([]nostrreq.Event{mostroInfo("0", "mainnet", now)}, now); !ok || fee != 0 {
		t.Fatalf("parseMostroInfoFee = (%v, %v), want a known fee of 0", fee, ok)
	}
}

func TestParseMostroInfoFeeMissing(t *testing.T) {
	now := time.Now()
	if _, ok := parseMostroInfoFee(nil, now); ok {
		t.Fatal("expected no fee")
	}
	if _, ok := parseMostroInfoFee([]nostrreq.Event{mostroInfo("0.99", "mainnet", now)}, now); ok {
		t.Fatal("a node the taker refuses must not set the fee")
	}
}

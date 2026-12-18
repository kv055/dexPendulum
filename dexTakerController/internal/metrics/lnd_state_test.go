package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestSetLNDWalletStateIsOneHot(t *testing.T) {
	SetLNDWalletState("LOCKED")
	SetLNDWalletState("rpc_active")

	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(LNDWalletState); err != nil {
		t.Fatalf("register: %v", err)
	}
	gathered, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	got := map[string]float64{}
	for _, mf := range gathered {
		for _, m := range mf.Metric {
			for _, lp := range m.Label {
				if lp.GetName() == "state" {
					got[lp.GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
	}
	if got["LOCKED"] != 0 {
		t.Fatalf("LOCKED = %v, want 0 after transition (all: %v)", got["LOCKED"], got)
	}
	if got["RPC_ACTIVE"] != 1 {
		t.Fatalf("RPC_ACTIVE = %v, want 1 (all: %v)", got["RPC_ACTIVE"], got)
	}
}

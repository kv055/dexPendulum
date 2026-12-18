package metrics

import (
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// LNDWalletState is a one-hot gauge of the last wallet state LND reported via
// /v1/state (NON_EXISTING, LOCKED, UNLOCKED, RPC_ACTIVE, SERVER_ACTIVE, ...).
// It is updated on every state poll, including during wallet bootstrap, so a
// Grafana alert on dex_lnd_wallet_state{state="LOCKED"} == 1 fires even when
// the wallet client never finished initializing.
var LNDWalletState = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "dex_lnd_wallet_state",
		Help: "1 for the wallet state LND last reported via /v1/state (one-hot by state label), 0 for previously seen states.",
	},
	[]string{"state"},
)

var (
	lndWalletStateMu   sync.Mutex
	lndWalletStateLast string
)

// SetLNDWalletState records the latest LND wallet state. Previously seen
// states drop to 0 so exactly one series is 1.
func SetLNDWalletState(state string) {
	state = strings.ToUpper(strings.TrimSpace(state))
	if state == "" {
		state = "UNKNOWN"
	}
	lndWalletStateMu.Lock()
	defer lndWalletStateMu.Unlock()
	if lndWalletStateLast != "" && lndWalletStateLast != state {
		LNDWalletState.WithLabelValues(lndWalletStateLast).Set(0)
	}
	LNDWalletState.WithLabelValues(state).Set(1)
	lndWalletStateLast = state
}

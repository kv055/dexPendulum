//go:build tradesim

// Package tradesim defines the isolated fixture shared by the two simulation binaries.
package tradesim

import (
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
)

const (
	DepositScenario = "hedgeless_deposit"
	DepositSat      = 100_000
	PriceEUR        = 50000
	OfferEUR        = 60000
	PrincipalSat    = 1_000_000
	WithdrawalSat   = 10_000
	NetworkSat      = 5_000
	SpotBPS         = 20
	DexBPS          = 10
	HedgeSat        = 2_000
)

// DatabaseURL deliberately cannot select an application host, role or database.
func DatabaseURL() string {
	port, err := strconv.ParseUint(os.Getenv("SIM_PORT"), 10, 16)
	password, decodeErr := hex.DecodeString(os.Getenv("SIM_PASSWORD"))
	if err != nil || port == 0 || decodeErr != nil || len(password) != 24 {
		panic("start the simulation with scripts/trade-simulation.sh")
	}
	name := "trade_sim"
	if raw := os.Getenv("SIM_CASE"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || n == 0 {
			panic("invalid simulation database index")
		}
		name += fmt.Sprintf("_%d", n)
	}
	return fmt.Sprintf("postgres://simulator:%x@127.0.0.1:%d/%s?sslmode=disable&connect_timeout=5", password, port, name)
}

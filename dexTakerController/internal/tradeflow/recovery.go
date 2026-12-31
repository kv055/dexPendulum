package tradeflow

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"dexTakerController/internal/cexaccount"
	"dexTakerController/internal/db"
)

// withdrawalLookback bounds how far back the withdrawal history-match guard looks
// when deciding whether a recovery retry would double-withdraw.
const withdrawalLookback = 7 * 24 * time.Hour

// cexDetailsBundle mirrors what bundleCexDetails writes into CexTransactionDetails.
type cexDetailsBundle struct {
	Spot       *cexaccount.SpotOrderResult `json:"spot"`
	Hedge      *cexaccount.HedgeOpenResult `json:"hedge"`
	Withdrawal *WithdrawalResult           `json:"withdrawal"`
}

// recoveryContext is the rebuilt view of a stuck row: its original order plus the
// step results recorded so far.
type recoveryContext struct {
	id      uint
	order   Order
	bundle  cexDetailsBundle
	lndAddr string
}

// loadRecoveryContext reconstructs the order and prior-step results from a row so a
// recovery entrypoint can resume it without the original request.
func loadRecoveryContext(tx *db.Transaction) (*recoveryContext, error) {
	meta, err := db.ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return nil, fmt.Errorf("parse DexOfferCreation: %w", err)
	}
	if len(meta.TradeflowOrder) == 0 {
		return nil, fmt.Errorf("row has no tradeflow order snapshot; cannot recover")
	}
	var order Order
	if err := json.Unmarshal(meta.TradeflowOrder, &order); err != nil {
		return nil, fmt.Errorf("unmarshal tradeflow order snapshot: %w", err)
	}

	var bundle cexDetailsBundle
	if len(tx.CexTransactionDetails) > 0 {
		if err := json.Unmarshal(tx.CexTransactionDetails, &bundle); err != nil {
			return nil, fmt.Errorf("unmarshal cex transaction details: %w", err)
		}
	}

	// The withdrawal target: the LND hub on hub/swap routes, or the direct
	// destination (e.g. our bisq wallet) on the direct route.
	lndAddr := strings.TrimSpace(meta.LNDReceiveAddress)
	if lndAddr == "" {
		lndAddr = strings.TrimSpace(tx.HubAddress)
	}
	if lndAddr == "" {
		lndAddr = strings.TrimSpace(tx.DestinationAddress)
	}
	return &recoveryContext{id: tx.ID, order: order, bundle: bundle, lndAddr: lndAddr}, nil
}

func (rc *recoveryContext) requestedSpotBTC() float64 {
	if rc.order.PlannedSpot != nil {
		return rc.order.PlannedSpot.QuantityBTC
	}
	return rc.order.BTCAmount
}

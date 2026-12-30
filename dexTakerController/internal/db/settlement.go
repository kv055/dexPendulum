package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// SettlementInput records statement totals, converted to EUR by the operator.
// Pointers distinguish an explicit zero from an omitted cost. Hedge net includes
// realized PnL, commissions and funding. Do not double count fees in spot debit.
type SettlementInput struct {
	Reference    string `json:"reference"`
	FiatCredit   *int64 `json:"fiat_credit_eur_cents"`
	SpotDebit    *int64 `json:"spot_debit_eur_cents"`
	HedgeNet     *int64 `json:"hedge_net_eur_cents"`
	InventoryNet *int64 `json:"inventory_net_eur_cents"`
	OtherFees    *int64 `json:"other_fees_eur_cents"`
	Reconciled   bool   `json:"all_balances_reconciled"`
}

type Settlement struct {
	SettlementInput
	Operator string `json:"operator"`
	Net      int64  `json:"net_eur_cents"`
}

func (in SettlementInput) calculate(tx *Transaction, operator string) (Settlement, error) {
	in.Reference = strings.TrimSpace(in.Reference)
	operator = strings.TrimSpace(operator)
	if operator == "" || strings.EqualFold(operator, "unknown") || len(in.Reference) < 6 || len(in.Reference) > 256 || !in.Reconciled {
		return Settlement{}, errors.New("operator, unique statement reference and reconciliation of all balances are required")
	}
	for _, n := range []*int64{in.FiatCredit, in.SpotDebit, in.HedgeNet, in.InventoryNet, in.OtherFees} {
		if n == nil || *n < -1e14 || *n > 1e14 {
			return Settlement{}, errors.New("all settlement entries must be explicit, bounded integer EUR cents")
		}
	}
	if *in.FiatCredit < 0 || *in.SpotDebit < 0 || *in.OtherFees < 0 {
		return Settlement{}, errors.New("credit, debit and fees cannot be negative")
	}
	if tx.Status == StatusDexPositionReleased {
		if *in.FiatCredit <= 0 || *in.SpotDebit <= 0 {
			return Settlement{}, errors.New("released sale requires both fiat credit and spot debit")
		}
		if strings.EqualFold(tx.FiatCurrency, "EUR") && *in.FiatCredit != int64(math.Round(tx.FiatAmount*100)) {
			return Settlement{}, errors.New("credit disagrees with settled EUR sale")
		}
	}
	if strings.EqualFold(strings.TrimSpace(tx.FiatCurrency), "EUR") {
		minimum, err := recordedSpotDebit(tx)
		if err != nil {
			return Settlement{}, err
		}
		if *in.SpotDebit < minimum {
			return Settlement{}, errors.New("debit below recorded spot cost including EUR commission")
		}
	}
	net := *in.FiatCredit - *in.SpotDebit + *in.HedgeNet + *in.InventoryNet - *in.OtherFees
	return Settlement{in, operator, net}, nil
}

// The normal CEX purchase and each hedgeless replacement store the same
// spot receipt under different envelopes. FilledFiat excludes commission.
type settlementPurchase struct {
	// NothingBought marks a refill attempt that provably spent nothing.
	NothingBought string `json:"nothing_bought"`
	Spot          *struct {
		Execution *struct {
			Filled json.Number `json:"filled_fiat"`
			Fees   []struct {
				Asset  string      `json:"asset"`
				Amount json.Number `json:"amount"`
			} `json:"fees"`
		} `json:"execution"`
	} `json:"spot"`
}

// recordedSpotDebit adds up the recorded purchases. In a trade that an operator
// closed by hand, purchases without a confirmed fill are left to the statement.
func recordedSpotDebit(tx *Transaction) (int64, error) {
	meta, err := ParseDexOfferCreation(tx.DexOfferCreation)
	if err != nil {
		return 0, errors.New("cannot verify stored trade metadata")
	}
	manual := meta.closedByOperator()
	var primary settlementPurchase
	var refill struct {
		Attempts []settlementPurchase `json:"attempts"`
	}
	if len(tx.CexTransactionDetails) > 0 && json.Unmarshal(tx.CexTransactionDetails, &primary) != nil {
		return 0, errors.New("cannot verify stored spot receipt")
	}
	if len(tx.BTCPoolRefillDetails) > 0 && json.Unmarshal(tx.BTCPoolRefillDetails, &refill) != nil {
		return 0, errors.New("cannot verify stored refill receipts")
	}
	var purchases []settlementPurchase
	for _, attempt := range refill.Attempts {
		if attempt.NothingBought == "" {
			purchases = append(purchases, attempt)
		}
	}
	if !manual && tx.TradeMode == "hedgeless_double_collateral" && tx.Status == StatusDexPositionReleased && len(purchases) == 0 {
		return 0, errors.New("released hedgeless sale lacks refill evidence")
	}
	if primary.Spot != nil {
		purchases = append(purchases, primary)
	}
	// Sum the exchange decimals exactly and round once to statement cents.
	total := new(big.Rat)
	for _, purchase := range purchases {
		if purchase.Spot == nil || purchase.Spot.Execution == nil {
			if manual {
				continue
			}
			return 0, errors.New("missing spot execution receipt")
		}
		exec := purchase.Spot.Execution
		fill, ok := new(big.Rat).SetString(exec.Filled.String())
		if !ok || fill.Sign() <= 0 {
			if manual {
				continue
			}
			return 0, errors.New("invalid recorded spot cost")
		}
		total.Add(total, fill)
		for _, fee := range exec.Fees {
			amount, ok := new(big.Rat).SetString(fee.Amount.String())
			if !ok || amount.Sign() < 0 || strings.TrimSpace(fee.Asset) == "" {
				return 0, errors.New("invalid recorded spot commission")
			}
			if strings.EqualFold(strings.TrimSpace(fee.Asset), "EUR") {
				total.Add(total, amount)
			}
		}
	}
	total.Mul(total, big.NewRat(100, 1))
	total.Add(total, big.NewRat(1, 2))
	cents := new(big.Int).Quo(total.Num(), total.Denom())
	if !cents.IsInt64() {
		return 0, errors.New("recorded spot cost exceeds settlement range")
	}
	return cents.Int64(), nil
}

// RecordSettlement never releases a reservation, marks a trade complete, or
// alters an existing statement. A repeated identical receipt is a read.
func (r *TransactionRepository) RecordSettlement(ctx context.Context, id uint, operator string, in SettlementInput) (Settlement, error) {
	unlock, err := r.LockExecution(ctx)
	if err != nil {
		return Settlement{}, err
	}
	defer unlock()
	tx, err := r.GetTransaction(id)
	if err != nil {
		return Settlement{}, err
	}
	if !tx.TransactionComplete || tx.TradeMode == "hedgeless_double_collateral" && tx.BTCPoolRefillStatus != "restored" {
		return Settlement{}, errors.New("finish trade and restore pool before recording settlement")
	}
	statement, err := in.calculate(tx, operator)
	if err != nil {
		return Settlement{}, err
	}
	raw, err := json.Marshal(statement)
	if err != nil {
		return Settlement{}, err
	}
	if tx.RealizedAt != nil {
		var old Settlement
		if json.Unmarshal(tx.RealizedSettlement, &old) == nil {
			previous, _ := json.Marshal(old)
			if string(previous) == string(raw) {
				return old, nil
			}
		}
		return Settlement{}, errors.New("transaction already has a different settlement")
	}
	result := r.db.WithContext(ctx).Exec(`UPDATE transactions SET total_transaction_pnl=?,realized_settlement=?::jsonb,
 realized_at=now(),updated_at=now() WHERE id=? AND deleted_at IS NULL AND updated_at=? AND (`+unsettledSQL+`)`,
		float64(statement.Net)/100, string(raw), id, tx.UpdatedAt)
	if result.Error != nil {
		return Settlement{}, fmt.Errorf("cannot record settlement: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return Settlement{}, fmt.Errorf("transaction changed or lacks financial activity: %w", ErrStaleTransaction)
	}
	return statement, nil
}

// Financially committed rows require reconciliation even if an old worker
// wrote a zero PnL. Pre-submission aborts with no financial evidence do not.
const unsettledSQL = `transaction_complete AND realized_at IS NULL AND
 (status='DexPositionReleased' OR cex_bitcoin_amount>0 OR dex_fiat_arrival IS NOT NULL
 OR cex_transaction_details IS NOT NULL OR cex_counter_position_open_details IS NOT NULL
 OR cex_to_dex_withdrawal_tx_details IS NOT NULL OR btc_pool_refill_details IS NOT NULL
 OR dex_offer_taken > '1970-01-01')`

// SQL NULL, a missing net value and a partial receipt must never become a
// zero loss through COALESCE or PostgreSQL's NULL-ignoring greatest().
const validSettlementSQL = `transaction_complete AND realized_at IS NOT NULL
 AND total_transaction_pnl IS NOT NULL
 AND length(trim(realized_settlement->>'reference')) >= 6
 AND length(trim(realized_settlement->>'operator')) > 0
 AND realized_settlement->'all_balances_reconciled' = 'true'::jsonb
 AND jsonb_typeof(realized_settlement->'net_eur_cents') = 'number'
 AND (realized_settlement->>'net_eur_cents')::bigint =
  (realized_settlement->>'fiat_credit_eur_cents')::bigint - (realized_settlement->>'spot_debit_eur_cents')::bigint
  + (realized_settlement->>'hedge_net_eur_cents')::bigint + (realized_settlement->>'inventory_net_eur_cents')::bigint
  - (realized_settlement->>'other_fees_eur_cents')::bigint
 AND round(total_transaction_pnl*100) = (realized_settlement->>'net_eur_cents')::bigint`

func (r *TransactionRepository) checkLossLimits(ctx context.Context) error {
	var missing, largest, total int64
	err := r.db.WithContext(ctx).Raw(`SELECT count(*) FILTER(WHERE (`+unsettledSQL+`)
 OR (realized_at IS NOT NULL AND (`+validSettlementSQL+`) IS NOT TRUE)),
 COALESCE(max(loss),0),COALESCE(sum(loss),0)
 FROM (SELECT *, CASE WHEN realized_at>=now()-interval '24 hours' THEN
 greatest(0,-(realized_settlement->>'net_eur_cents')::bigint) ELSE 0 END AS loss FROM transactions WHERE deleted_at IS NULL) t`).Row().Scan(&missing, &largest, &total)
	if err != nil {
		return fmt.Errorf("cannot verify realized losses: %w", err)
	}
	if missing > 0 {
		return errors.New("completed trade awaiting valid realized settlement")
	}
	if largest >= r.limits.MaxTradeLossCents || total >= r.limits.MaxDailyLossCents {
		return errors.New("realized loss limit reached in the last 24 hours")
	}
	return nil
}

// ExposureAges uses creation time, so retries and restarts cannot reset the
// clock. A zero is emitted for each empty class. A query failure emits no data.
func (r *TransactionRepository) ExposureAges(ctx context.Context) (map[string]float64, error) {
	var review, hedge, withdrawal, refill, unsettled, active float64
	err := r.db.WithContext(ctx).Raw(`WITH t AS (SELECT *, GREATEST(1,extract(epoch from now()-created_at)) age FROM transactions WHERE deleted_at IS NULL)
 SELECT coalesce(max(age) FILTER(WHERE (NOT transaction_complete AND status LIKE '%NeedsReview') OR btc_pool_refill_status='needs_review'),0),
 coalesce(max(age) FILTER(WHERE NOT transaction_complete AND cex_counter_position_open_details IS NOT NULL AND cex_counter_position_close_details->>'verified_at' IS NULL),0),
 coalesce(max(age) FILTER(WHERE NOT transaction_complete AND status IN ('CexTradeflowStarted','CexTradeSuccessful','CexCryptoWithdrawalInitiated','CexCryptoWithdrawalArrived')),0),
 coalesce(max(age) FILTER(WHERE trade_mode='hedgeless_double_collateral' AND btc_pool_refill_status IS DISTINCT FROM 'restored'),0),
 coalesce(max(age) FILTER(WHERE `+unsettledSQL+`),0),
 coalesce(max(age) FILTER(WHERE NOT transaction_complete),0) FROM t`).Row().Scan(&review, &hedge, &withdrawal, &refill, &unsettled, &active)
	if err != nil {
		return nil, err
	}
	return map[string]float64{"review": review, "hedge": hedge, "withdrawal": withdrawal, "refill": refill, "unsettled": unsettled, "active": active}, nil
}

package binance

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	sharedbinance "commons/cexclient/binance"
)

// WithdrawalBudget bounds the deductions allowed by the confirmed quote.
type WithdrawalBudget struct {
	MaxCommissionSat uint64
	MaxNetworkFeeSat uint64
}

// CheckBTCWithdrawal checks the same native Bitcoin network used by the
// withdrawal request. A default network such as BSC cannot satisfy this leg.
func (c *Client) CheckBTCWithdrawal(ctx context.Context, amountSat uint64, budget *WithdrawalBudget) error {
	resp, err := c.wallet.RestApi.CapitalAPI.AllCoinsInformation(ctx).Execute()
	if err != nil {
		return sharedbinance.WrapError("BTC withdrawal rules", false, err)
	}
	for _, coin := range resp.Data.Items {
		if coin.GetCoin() != "BTC" {
			continue
		}
		if !coin.GetWithdrawAllEnable() {
			return fmt.Errorf("binance: BTC withdrawals are disabled")
		}
		for _, network := range coin.GetNetworkList() {
			if network.GetNetwork() != "BTC" {
				continue
			}
			if !network.GetWithdrawEnable() || network.GetBusy() {
				return fmt.Errorf("binance: BTC network withdrawals are disabled or busy")
			}
			minimum, minOK := withdrawalRuleSats(network.GetWithdrawMin())
			maximum, maxOK := withdrawalRuleSats(network.GetWithdrawMax())
			step, stepOK := withdrawalRuleSats(network.GetWithdrawIntegerMultiple())
			fee, feeOK := withdrawalRuleSats(network.GetWithdrawFee())
			if !minOK || !maxOK || !stepOK || !feeOK || maximum < minimum || maximum == 0 || step == 0 {
				return fmt.Errorf("binance: invalid BTC network withdrawal rules")
			}
			// Commission might be paid in BTC, BNB or fiat. Before the
			// purchase every allowed BTC deduction must be withdrawable.
			lowest := amountSat
			if budget != nil {
				if fee > budget.MaxNetworkFeeSat {
					return fmt.Errorf("binance: BTC withdrawal fee of %d sats exceeds the quoted %d sats", fee, budget.MaxNetworkFeeSat)
				}
				if budget.MaxCommissionSat >= amountSat {
					return fmt.Errorf("binance: spot commission exhausts BTC withdrawal")
				}
				lowest -= budget.MaxCommissionSat
			}
			if lowest < minimum || amountSat > maximum || amountSat%step != 0 || (step > 1 && lowest != amountSat) || lowest <= fee {
				return fmt.Errorf("binance: BTC withdrawal range %d–%d sats violates network limits (min %d, max %d, step %d, fee %d sats)", lowest, amountSat, minimum, maximum, step, fee)
			}
			return c.checkWithdrawalQuestionnaire(ctx)
		}
	}
	return fmt.Errorf("binance: BTC network withdrawal rules unavailable")
}

func (c *Client) checkWithdrawalQuestionnaire(ctx context.Context) error {
	resp, err := c.wallet.RestApi.TravelRuleAPI.CheckQuestionnaireRequirements(ctx).Execute()
	if err != nil {
		return sharedbinance.WrapError("BTC withdrawal Travel Rule requirements", false, err)
	}
	code := strings.TrimSpace(resp.Data.GetQuestionnaireCountryCode())
	if code == "" || strings.EqualFold(code, "NIL") {
		return nil
	}
	return fmt.Errorf("binance: account requires Travel Rule withdrawal questionnaire (%s), which automated withdrawals do not support", code)
}

// Parse exact decimal limits without rounding a fractional satoshi or losing
// precision on a large exchange maximum.
func withdrawalRuleSats(value string) (uint64, bool) {
	whole, fraction, decimal := strings.Cut(value, ".")
	if decimal && fraction == "" {
		return 0, false
	}
	fraction = strings.TrimRight(fraction, "0")
	if whole == "" || len(fraction) > 8 {
		return 0, false
	}
	sats, err := strconv.ParseUint(whole+fraction+strings.Repeat("0", 8-len(fraction)), 10, 64)
	return sats, err == nil
}

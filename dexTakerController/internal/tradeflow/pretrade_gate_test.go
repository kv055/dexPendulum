package tradeflow

import (
	"testing"

	"dexTakerController/internal/pretrade"
)

func TestPreTradePassedIgnoresSkippedChecks(t *testing.T) {
	report := &pretrade.Report{OK: true, Checks: []pretrade.CheckResult{
		{Name: "capital", Passed: true, Status: pretrade.CheckStatusPassed},
		{Name: "fiat_controller", Passed: false, Status: pretrade.CheckStatusSkipped, Message: "skipped"},
	}}
	if ok, failed := preTradePassed(report, "onchain_hub"); !ok || len(failed) != 0 {
		t.Fatalf("preTradePassed = %v %v, want a skipped check to be non-blocking", ok, failed)
	}
	report.Checks[1].Status = pretrade.CheckStatusFailed
	if ok, failed := preTradePassed(report, "onchain_hub"); ok || len(failed) != 1 {
		t.Fatalf("preTradePassed = %v %v, want the failed check to block", ok, failed)
	}
}

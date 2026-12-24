package bitcoin

import (
	"fmt"
	"math"
	"time"
)

const defaultRequiredConfirmations = 1

// FeeAnalyzer processes network data to derive fee predictions
type FeeAnalyzer struct {
	feeEstimate  *FeeEstimate
	mempoolData  *MempoolData
	networkStats *NetworkStats
}

// NewFeeAnalyzer creates a new fee analyzer
func NewFeeAnalyzer() *FeeAnalyzer {
	return &FeeAnalyzer{}
}

// AnalyzeFeeDistribution analyzes current fee distribution in mempool
func (fa *FeeAnalyzer) AnalyzeFeeDistribution(data *MempoolData) error {
	if data == nil {
		return fmt.Errorf("mempool data cannot be nil")
	}

	fa.mempoolData = data

	if data.AverageFeeRate == 0 && data.MinFeeRate == 0 && data.MaxFeeRate == 0 {
		return fmt.Errorf("invalid fee distribution data")
	}

	return nil
}

// CalculateVirtualSize calculates transaction virtual size (vB) accounting for SegWit.
// Supported txType values: "P2PKH", "P2SH", "P2WPKH", "P2WSH", "P2TR".
// Input sizes are already expressed in virtual bytes (vB), so no extra discount is applied.
func (fa *FeeAnalyzer) CalculateVirtualSize(inputCount int, outputCount int, txType string) int64 {
	// Base overhead: version(4) + input count varint(1) + output count varint(1) + locktime(4)
	// plus ~0.5 vB witness marker/flag for SegWit transactions.
	virtualSize := int64(10)
	outputSize := int64(34)

	switch txType {
	case "P2PKH", "P2SH":
		virtualSize += int64(inputCount) * 150
	case "P2WPKH":
		virtualSize += 1 + int64(inputCount)*68
		outputSize = 31
	case "P2WSH":
		virtualSize += 1 + int64(inputCount)*70
		outputSize = 43
	case "P2TR":
		virtualSize += 1 + int64(inputCount)*58
		outputSize = 43
	default:
		virtualSize += int64(inputCount) * 150
	}

	virtualSize += int64(outputCount) * outputSize
	return virtualSize
}

// EstimateFeeForSpeed returns the fee rate for a given block confirmation target.
func (fa *FeeAnalyzer) EstimateFeeForSpeed(feeEstimate *FeeEstimate, target int) int64 {
	if feeEstimate == nil {
		return 0
	}
	switch {
	case target <= 1:
		return feeEstimate.ExpressFee
	case target <= 2:
		return feeEstimate.FastFee
	case target <= 6:
		return feeEstimate.StandardFee
	default:
		return feeEstimate.EconomicFee
	}
}

// CalculateTransactionFees computes actual fees for all four tiers given a virtual size.
func (fa *FeeAnalyzer) CalculateTransactionFees(txVirtualSize int64, feeEstimate *FeeEstimate) *TransactionCostEstimate {
	if feeEstimate == nil || txVirtualSize == 0 {
		return nil
	}

	const satoshiPerBTC = 100_000_000

	estimate := &TransactionCostEstimate{
		TransactionSize: txVirtualSize,
		Timestamp:       time.Now(),
	}

	estimate.EconomicFeeSat = feeEstimate.EconomicFee * txVirtualSize
	estimate.StandardFeeSat = feeEstimate.StandardFee * txVirtualSize
	estimate.FastFeeSat = feeEstimate.FastFee * txVirtualSize
	estimate.ExpressFeeSat = feeEstimate.ExpressFee * txVirtualSize

	estimate.EconomicFee = float64(estimate.EconomicFeeSat) / satoshiPerBTC
	estimate.StandardFee = float64(estimate.StandardFeeSat) / satoshiPerBTC
	estimate.FastFee = float64(estimate.FastFeeSat) / satoshiPerBTC
	estimate.ExpressFee = float64(estimate.ExpressFeeSat) / satoshiPerBTC

	estimate.EconomicInclusionTime = 60 * time.Minute
	estimate.StandardInclusionTime = 30 * time.Minute
	estimate.FastInclusionTime = 10 * time.Minute
	estimate.ExpressInclusionTime = 10 * time.Minute

	blockTime := 10 * time.Minute
	estimate.EconomicTime = estimate.EconomicInclusionTime + 5*blockTime
	estimate.StandardTime = estimate.StandardInclusionTime + 5*blockTime
	estimate.FastTime = estimate.FastInclusionTime + 5*blockTime
	estimate.ExpressTime = estimate.ExpressInclusionTime + 5*blockTime

	estimate.RecommendedTier = "standard"
	estimate.EstimatedConfidence = 0.90

	return estimate
}

func fullConfirmationTime(inclusion time.Duration, requiredConfirmations int, blockTime time.Duration) time.Duration {
	if requiredConfirmations < 1 {
		requiredConfirmations = defaultRequiredConfirmations
	}
	return inclusion + time.Duration(requiredConfirmations-1)*blockTime
}

func (fa *FeeAnalyzer) estimateTierConfirmationTime(feeRate int64, stats *NetworkStats, mempool *MempoolData, fallbackBlocks int, requiredConfirmations int) (time.Duration, time.Duration) {
	blockTime := 10 * time.Minute
	if stats != nil && stats.AverageBlockTime > 0 {
		blockTime = stats.AverageBlockTime
	}

	inclusionBlocks := fallbackBlocks
	if projectedBlocks := fa.estimateProjectedInclusionBlocks(feeRate, mempool); projectedBlocks > 0 {
		inclusionBlocks = projectedBlocks
	}

	inclusionTime := time.Duration(inclusionBlocks) * blockTime
	return inclusionTime, fullConfirmationTime(inclusionTime, requiredConfirmations, blockTime)
}

func (fa *FeeAnalyzer) estimateProjectedInclusionBlocks(feeRate int64, mempool *MempoolData) int {
	if mempool == nil || len(mempool.ProjectedBlocks) == 0 {
		return 0
	}

	for i, block := range mempool.ProjectedBlocks {
		if len(block.FeeRange) == 0 {
			continue
		}

		minFee := block.FeeRange[0]
		maxFee := block.FeeRange[len(block.FeeRange)-1]
		if minFee > maxFee {
			minFee, maxFee = maxFee, minFee
		}

		if feeRate >= maxFee {
			return i + 1
		}
		if feeRate >= minFee {
			return i + 1
		}
	}

	lastBlock := mempool.ProjectedBlocks[len(mempool.ProjectedBlocks)-1]
	if len(lastBlock.FeeRange) == 0 {
		return len(mempool.ProjectedBlocks) + 1
	}

	lastMinFee := lastBlock.FeeRange[0]
	if lastFee := lastBlock.FeeRange[len(lastBlock.FeeRange)-1]; lastFee < lastMinFee {
		lastMinFee = lastFee
	}
	if feeRate >= lastMinFee {
		return len(mempool.ProjectedBlocks)
	}

	// Extrapolate beyond the visible projections rather than falling back to a fixed hardcoded hour.
	step := int(math.Max(1, math.Ceil(float64(lastMinFee-feeRate)/math.Max(1, float64(lastMinFee)/4))))
	return len(mempool.ProjectedBlocks) + step
}

// DetermineCongestionLevel classifies network congestion based on mempool size.
func (fa *FeeAnalyzer) DetermineCongestionLevel(stats *NetworkStats) string {
	if stats == nil {
		return "unknown"
	}

	const (
		lowThresholdMB    = 5
		mediumThresholdMB = 50
		highThresholdMB   = 100
	)

	mempoolMB := stats.MempoolSize / (1024 * 1024)

	switch {
	case mempoolMB < lowThresholdMB:
		return "low"
	case mempoolMB < mediumThresholdMB:
		return "low_medium"
	case mempoolMB < highThresholdMB:
		return "medium"
	default:
		return "high"
	}
}

// CalculateConfirmationProbability returns a per-block probability array (indices 0–10)
// for a transaction paying feeRate sat/vB at the current network estimate.
func (fa *FeeAnalyzer) CalculateConfirmationProbability(feeRate int64, estimate *FeeEstimate) []float64 {
	probabilities := make([]float64, 11)

	for i := 0; i <= 10; i++ {
		var p float64
		switch {
		case feeRate >= estimate.ExpressFee:
			p = 1.0 - float64(i)*0.05
		case feeRate >= estimate.FastFee:
			if i <= 2 {
				p = 1.0 - float64(i)*0.1
			} else {
				p = 0.8 - float64(i-2)*0.05
			}
		case feeRate >= estimate.StandardFee:
			if i <= 6 {
				p = 0.9 - float64(i)*0.05
			} else {
				p = 0.6 - float64(i-6)*0.03
			}
		case feeRate >= estimate.EconomicFee:
			p = 0.7 - float64(i)*0.05
		default:
			p = 0.3 - float64(i)*0.02
		}
		if p < 0 {
			p = 0
		}
		if p > 1 {
			p = 1
		}
		probabilities[i] = p
	}

	return probabilities
}

// BlendEstimates applies congestion-based adjustments to fee estimates.
// During high congestion all tiers are buffered +20% and confidence is reduced.
func (fa *FeeAnalyzer) BlendEstimates(estimate *FeeEstimate, stats *NetworkStats) *FeeEstimate {
	if estimate == nil {
		return nil
	}

	blended := *estimate

	if stats != nil && stats.CongestionLevel == "high" {
		blended.EconomicFee = blended.EconomicFee * 120 / 100
		blended.StandardFee = blended.StandardFee * 120 / 100
		blended.FastFee = blended.FastFee * 120 / 100
		blended.ExpressFee = blended.ExpressFee * 120 / 100
		blended.Confidence = blended.Confidence * 0.9
	}

	return &blended
}

// AnalyzeAndPredict performs full analysis to produce a transaction cost estimate.
func (fa *FeeAnalyzer) AnalyzeAndPredict(feeEstimate *FeeEstimate, stats *NetworkStats, txVirtualSize int64, txType string) *TransactionCostEstimate {
	return fa.AnalyzeAndPredictWithConfirmations(feeEstimate, stats, txVirtualSize, txType, defaultRequiredConfirmations)
}

// AnalyzeAndPredictWithConfirmations performs full analysis for a caller-selected
// confirmation target between 1 and 6 blocks.
func (fa *FeeAnalyzer) AnalyzeAndPredictWithConfirmations(feeEstimate *FeeEstimate, stats *NetworkStats, txVirtualSize int64, txType string, requiredConfirmations int) *TransactionCostEstimate {
	if feeEstimate == nil {
		return nil
	}

	blendedEstimate := fa.BlendEstimates(feeEstimate, stats)
	costEstimate := fa.CalculateTransactionFees(txVirtualSize, blendedEstimate)

	if costEstimate != nil {
		economicInclusion, economicFull := fa.estimateTierConfirmationTime(blendedEstimate.EconomicFee, stats, fa.mempoolData, 6, requiredConfirmations)
		standardInclusion, standardFull := fa.estimateTierConfirmationTime(blendedEstimate.StandardFee, stats, fa.mempoolData, 3, requiredConfirmations)
		fastInclusion, fastFull := fa.estimateTierConfirmationTime(blendedEstimate.FastFee, stats, fa.mempoolData, 2, requiredConfirmations)
		expressInclusion, expressFull := fa.estimateTierConfirmationTime(blendedEstimate.ExpressFee, stats, fa.mempoolData, 1, requiredConfirmations)

		costEstimate.EconomicInclusionTime = economicInclusion
		costEstimate.StandardInclusionTime = standardInclusion
		costEstimate.FastInclusionTime = fastInclusion
		costEstimate.ExpressInclusionTime = expressInclusion
		costEstimate.EconomicTime = economicFull
		costEstimate.StandardTime = standardFull
		costEstimate.FastTime = fastFull
		costEstimate.ExpressTime = expressFull

		if stats != nil {
			costEstimate.NetworkCongestion = fa.DetermineCongestionLevel(stats)
		} else {
			costEstimate.NetworkCongestion = "unknown"
		}

		if feeEstimate != nil {
			costEstimate.EstimatedConfidence = feeEstimate.Confidence
		}
	}

	return costEstimate
}

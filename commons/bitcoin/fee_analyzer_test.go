package bitcoin

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestAnalyzeAndPredictUsesMempoolBlocksForTierTimes(t *testing.T) {
	analyzer := NewFeeAnalyzer()
	err := analyzer.AnalyzeFeeDistribution(&MempoolData{
		ProjectedBlocks: []MempoolBlockProjection{
			{FeeRange: []int64{40, 60}},
			{FeeRange: []int64{20, 39}},
			{FeeRange: []int64{10, 19}},
			{FeeRange: []int64{5, 9}},
		},
		AverageFeeRate: 20,
		MinFeeRate:     5,
		MaxFeeRate:     60,
	})
	if err != nil {
		t.Fatalf("AnalyzeFeeDistribution returned error: %v", err)
	}

	estimate := analyzer.AnalyzeAndPredictWithConfirmations(&FeeEstimate{
		EconomicFee: 5,
		StandardFee: 20,
		FastFee:     40,
		ExpressFee:  60,
		Confidence:  0.95,
	}, &NetworkStats{
		AverageBlockTime: 10 * time.Minute,
		MempoolSize:      60 * 1024 * 1024,
	}, 120, "P2WPKH", 6)

	if estimate == nil {
		t.Fatal("AnalyzeAndPredict returned nil estimate")
	}

	if estimate.ExpressInclusionTime != 10*time.Minute {
		t.Fatalf("ExpressInclusionTime = %v, want 10m", estimate.ExpressInclusionTime)
	}
	if estimate.FastInclusionTime != 10*time.Minute {
		t.Fatalf("FastInclusionTime = %v, want 10m", estimate.FastInclusionTime)
	}
	if estimate.StandardInclusionTime != 20*time.Minute {
		t.Fatalf("StandardInclusionTime = %v, want 20m", estimate.StandardInclusionTime)
	}
	if estimate.EconomicInclusionTime != 40*time.Minute {
		t.Fatalf("EconomicInclusionTime = %v, want 40m", estimate.EconomicInclusionTime)
	}

	if estimate.ExpressTime != 60*time.Minute {
		t.Fatalf("ExpressTime = %v, want 60m", estimate.ExpressTime)
	}
	if estimate.StandardTime != 70*time.Minute {
		t.Fatalf("StandardTime = %v, want 70m", estimate.StandardTime)
	}
	if estimate.EconomicTime != 90*time.Minute {
		t.Fatalf("EconomicTime = %v, want 90m", estimate.EconomicTime)
	}
}

func TestEstimateProjectedInclusionBlocksExtrapolatesBelowVisibleRange(t *testing.T) {
	analyzer := NewFeeAnalyzer()

	blocks := analyzer.estimateProjectedInclusionBlocks(2, &MempoolData{
		ProjectedBlocks: []MempoolBlockProjection{
			{FeeRange: []int64{30, 40}},
			{FeeRange: []int64{20, 29}},
			{FeeRange: []int64{10, 19}},
		},
	})

	if blocks != 7 {
		t.Fatalf("projected blocks = %d, want 7", blocks)
	}
}

func TestCalculateVirtualSizeNoDoubleSegWitDiscount(t *testing.T) {
	analyzer := NewFeeAnalyzer()
	// 1-in, 2-out P2WPKH: 10 + 1 (segwit marker/flag) + 68 + 2*31 = 141 vB
	if got := analyzer.CalculateVirtualSize(1, 2, "P2WPKH"); got != 141 {
		t.Fatalf("P2WPKH 1-in/2-out = %d vB, want 141", got)
	}
	// 1-in, 2-out P2PKH: 10 + 150 + 2*34 = 228 vB
	if got := analyzer.CalculateVirtualSize(1, 2, "P2PKH"); got != 228 {
		t.Fatalf("P2PKH 1-in/2-out = %d vB, want 228", got)
	}
	// 1-in, 2-out P2TR: 10 + 1 + 58 + 2*43 = 155 vB
	if got := analyzer.CalculateVirtualSize(1, 2, "P2TR"); got != 155 {
		t.Fatalf("P2TR 1-in/2-out = %d vB, want 155", got)
	}
}

func TestNetworkFetcherBlockHeightPathAndPredictorConcurrency(t *testing.T) {
	var hitTipPath string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/blocks/tip/height", func(w http.ResponseWriter, r *http.Request) {
		hitTipPath = r.URL.Path
		_, _ = w.Write([]byte(`890123`))
	})
	mux.HandleFunc("/api/v1/fees/recommended", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"fastestFee":12,"halfHourFee":8,"hourFee":5,"economyFee":3,"minimumFee":1}`))
	})
	mux.HandleFunc("/api/v1/fees/mempool-blocks", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"blockVSize":1000000,"nTx":2500,"medianFee":10,"feeRange":[5,10,20]}]`))
	})
	mux.HandleFunc("/api/v1/lightning/statistics/latest", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"latest":{"med_fee_rate":50,"avg_base_fee_mtokens":1000}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	fetcher := &NetworkDataFetcher{
		client:    srv.Client(),
		baseURL:   srv.URL + "/api/v1",
		userAgent: "test",
	}
	height, err := fetcher.FetchBlockHeight()
	if err != nil {
		t.Fatalf("FetchBlockHeight: %v", err)
	}
	if height != 890123 || hitTipPath != "/api/blocks/tip/height" {
		t.Fatalf("height=%d path=%q, want 890123 /api/blocks/tip/height", height, hitTipPath)
	}

	// Verify concurrent reads + writes on BitcoinFeePredictor are race-free.
	bp := NewBitcoinFeePredictorWithClient(srv.Client())
	bp.mu.Lock()
	bp.lastFeeData = &FeeEstimate{EconomicFee: 3, StandardFee: 8, FastFee: 12, ExpressFee: 17, Confidence: 0.95}
	bp.lastNetStats = &NetworkStats{MempoolSize: 10_000_000, TransactionCount: 2500, AverageBlockTime: 10 * time.Minute, LastBlockHeight: 890123, CongestionLevel: "medium"}
	bp.lastUpdateTime = time.Now()
	bp.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_, _ = bp.GetDetailedRecommendation(1, 2, "P2WPKH")
				_, _ = bp.GetNetworkConditionsSummary()
				_ = bp.IsDataStale(time.Minute)
				_ = bp.EstimateLightningRoutingFee(0.01)
			}
		}()
	}
	for i := 0; i < 10; i++ {
		bp.mu.Lock()
		bp.lastFeeData = &FeeEstimate{EconomicFee: 4, StandardFee: 9, FastFee: 14, ExpressFee: 19, Confidence: 0.95}
		bp.lastUpdateTime = time.Now()
		bp.mu.Unlock()
	}
	wg.Wait()
}

// Package binance owns construction of the official Binance SDK clients.
package binance

import (
	"net/url"
	"strings"
	"time"

	futures "github.com/binance/binance-connector-go/clients/derivativestradingusdsfutures"
	spot "github.com/binance/binance-connector-go/clients/spot"
	wallet "github.com/binance/binance-connector-go/clients/wallet"
	"github.com/binance/binance-connector-go/common/v2/common"
)

const defaultTimeout = 20 * time.Second

// Options configures official SDK clients. Retries are always disabled because
// Taker Controller owns reconciliation of potentially mutating requests.
type Options struct {
	BaseURL             string
	WebsocketAPIBaseURL string
	WebsocketStreamsURL string
	Timeout             time.Duration
}

func configuration(apiKey, apiSecret string, opts Options) *common.ConfigurationRestAPI {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	configOpts := []common.ConfigurationRestAPIOption{
		common.WithApiKey(apiKey),
		common.WithApiSecret(apiSecret),
		common.WithTimeout(timeout),
		common.WithRetries(0),
	}
	if baseURL := strings.TrimRight(opts.BaseURL, "/"); baseURL != "" {
		configOpts = append(configOpts, common.WithBasePath(baseURL))
	}
	return common.NewConfigurationRestAPI(configOpts...)
}

func NewSpot(apiKey, apiSecret string, opts Options) *spot.BinanceSpotClient {
	return spot.NewBinanceSpotClient(spot.WithRestAPI(configuration(apiKey, apiSecret, opts)))
}

func NewWallet(apiKey, apiSecret string, opts Options) *wallet.BinanceWalletClient {
	return wallet.NewBinanceWalletClient(wallet.WithRestAPI(configuration(apiKey, apiSecret, opts)))
}

func NewFutures(apiKey, apiSecret string, opts Options) *futures.BinanceDerivativesTradingUsdsFuturesClient {
	// The shared REST configuration defaults to https://api.binance.com (spot).
	// USDⓈ-M futures endpoints only exist on fapi.binance.com; sending them to
	// the spot host yields an empty 403 from the edge.
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = common.DerivativesTradingUsdsFuturesRestApiProdUrl
	}
	wsAPIBaseURL := strings.TrimRight(opts.WebsocketAPIBaseURL, "/")
	if wsAPIBaseURL == "" {
		wsAPIBaseURL = common.DerivativesTradingUsdsFuturesWebsocketApiProdUrl
	}
	wsAPIOptions := []common.ConfigurationWebsocketApiOption{
		common.WithWsApiKey(apiKey),
		common.WithWsApiSecret(apiSecret),
		common.WithWsTimeout(timeout(opts)),
	}
	wsAPIOptions = append(wsAPIOptions, common.WithWsAPIBasePath(wsAPIBaseURL))
	wsStreamBaseURL := strings.TrimRight(opts.WebsocketStreamsURL, "/")
	if wsStreamBaseURL == "" {
		wsStreamBaseURL = common.DerivativesTradingUsdsFuturesWebsocketStreamsProdUrl
	}
	wsStreamOptions := []common.ConfigurationWebsocketStreamsOption{
		common.WithWsStreamsBasePath(wsStreamBaseURL),
	}
	return futures.NewBinanceDerivativesTradingUsdsFuturesClient(
		futures.WithRestAPI(configuration(apiKey, apiSecret, Options{
			BaseURL:             baseURL,
			WebsocketAPIBaseURL: opts.WebsocketAPIBaseURL,
			WebsocketStreamsURL: opts.WebsocketStreamsURL,
			Timeout:             opts.Timeout,
		})),
		futures.WithWebsocketAPI(common.NewConfigurationWebsocketApi(wsAPIOptions...)),
		futures.WithWebsocketStreams(common.NewConfigurationWebsocketStreams(wsStreamOptions...)),
	)
}

// FuturesStreamURLs builds the two single-stream endpoints. The SDK's
// combined-stream helper sends ?streams= for both, but the private endpoint
// requires listenKey and events. Never log the private URL.
func FuturesStreamURLs(opts Options, symbol, listenKey string) (market, private string) {
	baseURL := strings.TrimRight(opts.WebsocketStreamsURL, "/")
	if baseURL == "" {
		baseURL = common.DerivativesTradingUsdsFuturesWebsocketStreamsProdUrl
	}
	market = baseURL + "/market/ws/" + url.PathEscape(strings.ToLower(symbol)) + "@markPrice@1s"
	private = baseURL + "/private/ws?listenKey=" + url.QueryEscape(listenKey) + "&events=ACCOUNT_UPDATE"
	return market, private
}

func timeout(opts Options) time.Duration {
	if opts.Timeout > 0 {
		return opts.Timeout
	}
	return defaultTimeout
}

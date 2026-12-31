# dexTakerController Documentation

This documentation mirrors the production Go source tree. Each Markdown file describes the role, runtime behavior, declarations, and dependencies of its matching source file.

- [Rules for purchase, hedge and transfer](exchange-rules.md) - what every trade does when an exchange step fails or stays unknown, or when the DEX ends the trade early

- [internal/accounthealth/accounthealth.go](internal/accounthealth/accounthealth.md) - package `accounthealth`
- [internal/api/server.go](internal/api/server.md) - package `api`
- [internal/bitcoin/network_fetcher.go](internal/bitcoin/network_fetcher.md) - package `bitcoin`
- [internal/db/database.go](internal/db/database.md) - package `db`
- [internal/db/models.go](internal/db/models.md) - package `db`
- [internal/db/repository.go](internal/db/repository.md) - package `db`
- [internal/db/wallet_addresses.go](internal/db/wallet_addresses.md) - package `db`
- [internal/exchanges/cex/binance/client.go](internal/exchanges/cex/binance/client.md) - package `binance`
- [internal/exchanges/cex/coinbase/client.go](internal/exchanges/cex/coinbase/client.md) - package `coinbase`
- [internal/exchanges/cex/kraken/client.go](internal/exchanges/cex/kraken/client.md) - package `kraken`
- [internal/exchanges/dex/bisq/client.go](internal/exchanges/dex/bisq/client.md) - package `bisq`
- [internal/exchanges/dex/hodlhodl/client.go](internal/exchanges/dex/hodlhodl/client.md) - package `hodlhodl`
- [internal/exchanges/dex/hodlhodl/models.go](internal/exchanges/dex/hodlhodl/models.md) - package `hodlhodl`
- [internal/exchanges/dex/robosats/client.go](internal/exchanges/dex/robosats/client.md) - package `robosats`
- [internal/healthcheck/healthcheck.go](internal/healthcheck/healthcheck.md) - package `healthcheck`
- [internal/hummingbot/client.go](internal/hummingbot/client.md) - package `hummingbot`
- [internal/hummingbot/models.go](internal/hummingbot/models.md) - package `hummingbot`
- [internal/openclaw/client.go](internal/openclaw/client.md) - package `openclaw`
- [internal/openclaw/mock_server.go](internal/openclaw/mock_server.md) - package `openclaw`
- [internal/openclaw/protocol.go](internal/openclaw/protocol.md) - package `openclaw`
- [internal/wallethub/binance_bridge.go](internal/wallethub/binance_bridge.md) - package `lnd`
- [internal/wallethub/exchange_bridge.go](internal/wallethub/exchange_bridge.md) - package `lnd`
- [internal/wallethub/kraken_bridge.go](internal/wallethub/kraken_bridge.md) - package `lnd`
- [internal/wallethub/lnd_client.go](internal/wallethub/lnd_client.md) - package `lnd`
- [internal/wallethub/lnd_lightning.go](internal/wallethub/lnd_lightning.md) - package `lnd`
- [main.go](main.md) - package `main`

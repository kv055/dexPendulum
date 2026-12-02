# Co-hosted public monitor

The public monitor is a second, read-only instance of the dex Monitor served
from the **same prod server** as the operator stack. It shows only the
**dex Monitor** and **Statistics** tabs, with no login. There is no Taker
Controller, no Fiat Controller, no LND, no exchange API keys, and no separate
database to keep in sync: it reads the same Postgres, through a restricted
role, that the trading stack already writes.

Nothing is duplicated: the public instance shares Postgres, Tor (fee fetches
through `tor:9050`), the unified-api container (which gains a second
read-only listener), and the same nginx edge container (a second, internal
vhost); public traffic arrives through a Cloudflare Tunnel. Bisq containers
are not needed at all: the public instance never talks to Bisq; offers arrive
via the database the existing snapshot worker already feeds.

| Piece | File |
|---|---|
| Service (profile `public`) | `docker-compose.yml`, service `dexmonitor-public` |
| unified-api read-only listener | `dexUnifiedApi/cmd/server/public_listener.go` (`PUBLIC_LISTEN_ADDR`) |
| Restricted DB role `dex_monitor_public` | `dexUnifiedApi/db/bootstrap.go` (`POSTGRES_MONITOR_PUBLIC_PASSWORD`) |
| PUBLIC_EDITION app switch | `dexMonitor/cmd/server/public_edition.go` |
| Edge (security boundary) | `nginx/public.conf` (internal `:8080` vhost) |
| Cloudflare Tunnel connector | `docker-compose.yml`, service `cloudflared` (`CLOUDFLARE_TUNNEL_TOKEN`) |
| Outside check | `scripts/public-edge-check.sh`, workflow `public-monitor-check.yml` |

## What PUBLIC_EDITION=true does

- **dexMonitor** serves `/api/past_offers`, `/api/past_offers/{id}/lifecycle`,
  `/api/ohlc`, `/api/payment_method_groups`, `/api/dashboard/analytics` and
  `/api/statistics` without a session, skips its startup writes (it cannot
  write anything anyway), disables the session-store cleanup goroutine, and
  reads runtime settings from env instead of `app_settings`.
- **unified-api** (separate listener, `PUBLIC_LISTEN_ADDR`, e.g. `:5011`)
  serves `GET /api/live_offers{,/counts,/{id}/lifecycle}`, `/ws/live_offers`,
  `GET /api/trade_cost_config` and a stripped `GET /api/cex_permissions`.
  Nothing publishes the port; only the public nginx vhost would proxy to it.
- The frontend gets `<meta name="dexpendulum-edition" content="public">` and
  shows only the two tabs, no login, no Metrics link, no logout, no shared
  exchange switches. The execution panel explains "Trading isn't available on
  the public monitor." instead of operator reasons.

Every other route still needs a session, including login and registration.
The `dex_monitor_public` role is rebuilt from nothing on every unified-api
reconciliation (REVOKE ALL, then explicit grants): full SELECT on the
reporting tables, column-only SELECT on `accounts`/`api_keys` (never the key,
secret, login or contact details), and nothing else — no sessions, no
settings, no writes.

Pricing needs no seed co-hosted: the real taker controller keeps the
capability checks and fee tables fresh, so `MM_CEX_CAPABILITY_MAX_AGE` keeps
the operator default (30m).

## Activation (what is committed)

The stack default is **off**: `dexmonitor-public` and `cloudflared` sit behind
compose profile `public` and the unified-api listener behind
`PUBLIC_LISTEN_ADDR`, all inert until the env bundle sets:

```dotenv
POSTGRES_MONITOR_PUBLIC_PASSWORD=<openssl rand -hex 24>
PUBLIC_LISTEN_ADDR=:5011
COMPOSE_PROFILES=public
CLOUDFLARE_TUNNEL_TOKEN=<token of the dexmonitor-public tunnel>
```

With these set (they are, in the current bundle):

1. `docker compose up -d --wait` — on the VPS this happens through the
   normal transactional deploy — recreates unified-api, whose startup
   reconciles `dex_monitor_public`, starts `dexmonitor-public`, and starts
   `cloudflared`, whose healthcheck (`cloudflared tunnel ready`) passes only
   once the tunnel is connected to Cloudflare.
2. The deploy digest tooling pins `dexmonitor-public` to whatever
   `dexmonitor` resolved to (same image reference = alias), so it always
   moves with the operator image instead of freezing at its first pull.
3. `scripts/compose-validate.sh` asserts the public services' restricted
   shape (restricted role URL, no secrets, loopback-only publish, a pinned
   read-only `cloudflared` without ports, nginx `:8080` unpublished), and
   `scripts/validate-env-contract.sh` refuses a bundle that enables the
   profile without the role password or the tunnel token.

`docker-compose.override.yml` keeps `cloudflared` off on developer stacks
(`profiles: !override`): the env bundle is shared with production, and a
second connector on the same tunnel would receive a share of the public
traffic.

## Public edge: Cloudflare Tunnel

`dexmonitor.live` is a Cloudflare zone (Free plan; the domain stays
registered at GoDaddy with Cloudflare's nameservers). Its `@` and `www`
records are proxied CNAMEs to `<tunnel-id>.cfargotunnel.com`, so no DNS record
points at the server and nothing new listens on the internet:

```
browser --TLS--> Cloudflare edge --tunnel--> cloudflared --http--> nginx:8080 --> dexmonitor-public:5000
                                                                              \-> unified-api:5011
```

- The tunnel `dexmonitor-public` is managed remotely (Zero Trust → Networks →
  Tunnels). Its ingress maps `dexmonitor.live` and `www.dexmonitor.live` to
  `http://nginx:8080` and everything else to 404.
- Cloudflare terminates TLS, so the server holds no certificate for this
  domain and there is nothing to renew.
- `nginx/public.conf` takes the visitor address from `CF-Connecting-IP`
  (trusted only from private ranges, i.e. from inside the compose network),
  so its per-IP rate limits apply per visitor. `www` redirects to the apex.
- The operator vhost (`nginx/nginx.conf`, `:80`/`:443`, `server_name _`) is
  untouched and never sees tunnel traffic.

To rotate the token: refresh it on the tunnel in the Cloudflare dashboard,
put the new value in `.env` and commit (the post-commit hook re-encrypts the
bundle); the next deploy restarts `cloudflared` with it.

## Previewing on the VPS

```bash
ssh -L 5003:127.0.0.1:5003 prod
# then open http://127.0.0.1:5003 in a browser
```

Live offers (`/api/live_offers`, `/ws/live_offers`) come from unified-api's
public listener, which only the nginx vhost proxies; the loopback preview
therefore shows everything except the live-offers section. Statistics, past
offers and analytics work fully.

## Checking from outside

```bash
scripts/public-edge-check.sh https://dexmonitor.live                 # boundary
CHECK_ROUTES=1 scripts/public-edge-check.sh https://dexmonitor.live  # routes priced
```

`public-monitor-check.yml` repeats that check hourly once the
`PUBLIC_DEPLOY_ENABLED`/`PUBLIC_HOSTNAME` repository variables are set.

# `internal/wallethub/lnd_client.go`

Source package: `lnd`

LND client: wallet start-up (seed, init, unlock, macaroon), static channel
backups, on-chain wallet and simple Lightning payments. It uses LND's official
gRPC stubs (`lnrpc`, `walletrpc`, `routerrpc`).

## Connection (`lnd_conn.go`)

- `LND_HOST` is LND's gRPC `host:port`. A REST URL on port 8080
  (`https://lnd:8080`) maps to port 10009 on the same host. Every other form is
  refused with `ErrInvalidHost`.
- TLS trusts only the certificate in `LND_TLS_CERT_PATH`. The macaroon is sent
  only over TLS.
- Calls are never retried automatically. Unary calls time out after 30 seconds.

## Errors

| Situation | Error | Meaning |
|-----------|-------|---------|
| LND answered with an error | `*LNDAPIError` (gRPC code, LND's text in `Detail`) | LND refused or failed the call |
| No answer: connection lost, timeout, cancelled | wraps a `net.Error`; timeouts and cancellations also match `context.DeadlineExceeded` / `context.Canceled` | **Unknown.** A payment, broadcast or channel open may have happened. Look it up, never repeat it blindly |

## Start-up (`New`)

1. Wait until LND answers.
2. `NON_EXISTING`: restore from the supplied seed, or generate one and persist it
   **before** creating the wallet. `LOCKED`: unlock.
3. Wait for `RPC_ACTIVE`. If LND restarts meanwhile, unlock again (at most three
   times a minute; a wrong password stops at once).
4. Load the macaroon, then restore or export the channel backups.

## Tests

`go test ./internal/wallethub` uses an in-process gRPC server. To run the client
against real LND nodes on a throwaway regtest chain (needs Docker):

```sh
LND_REGTEST_DOCKER=1 go test ./internal/wallethub -run TestRealLND -v
```

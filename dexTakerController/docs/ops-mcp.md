# Ops MCP server (read-only)

`/taker-mcp` is a [Model Context Protocol](https://modelcontextprotocol.io) server that lets an
agent (Claude Code or another MCP client) diagnose stuck, failed or disputed trades. It
**only reads**: it cannot release BTC, confirm fiat, open disputes, message counterparties,
move funds or change settings. Those stay human actions in dexMonitor.

## How it works

- It ships in the taker-controller image next to `/controller` and speaks MCP over stdio.
- Every tool is a `GET` against the taker's existing internal API on loopback
  (`TAKER_MCP_API_URL`, default `http://127.0.0.1:5001`). It authenticates with the
  container's own `INTERNAL_API_SECRET` and tags each request with
  `X-Dashboard-Operator: mcp-agent`.
- The HTTP transport rejects every non-GET request, so a new tool can't add a write path
  by accident (`internal/opsmcp/client.go`).
- Responses are redacted before they reach the agent (`internal/opsmcp/redact.go`):
  - Secrets (tokens, passwords, macaroons, seeds, keys) become `[redacted]`.
  - Counterparty payment details and personal fields (IBAN, holder or sender name, email,
    phone, …) are partially masked, e.g. `DE***00`.
- There's no new network listener. Access is whoever can `docker exec` into the container,
  which in practice means your SSH key.

## Connect

Claude Code against prod:

```bash
claude mcp add taker-ops -- ssh prod docker exec -i dexarbtrading-taker-controller-1 /taker-mcp
```

Local stack: drop the `ssh prod` part.

## Tools

| Tool | Source |
| --- | --- |
| `list_attention_transactions` | incomplete trades in `*NeedsReview` / `*Failed` status, with a pool refill in `needs_review`, or idle for longer than `stale_after_hours` (default 6); most urgent first |
| `list_transactions` | `GET /api/transactions` (filters, max 200 per page) |
| `get_transaction` | `GET /api/transactions/{id}` |
| `get_stats` | `GET /api/stats` |
| `get_service_health` | `/readyz`, `/health`, `/api/service-versions` |
| `get_operator_settings` | pre-trade settings and transactional liquidity |
| `get_dex_pending_liquidity` | BTC locked in open DEX positions |
| `get_cex_balances`, `get_cex_hedge_positions`, `get_cex_spot_trades` | live exchange data for one provider |
| `get_cex_withdrawal_track` | one exchange withdrawal, plus its mempool transaction |
| `get_lnd_wallet`, `get_lnd_wallet_state`, `get_lsp_channel_status`, `list_submarine_swaps` | Lightning side |
| `get_bisq_wallet_balances`, `list_bisq_wallet_transactions` | Bisq daemon wallet |

## Known gaps (next steps)

- **No live venue state per trade.** Tools return the stored record, not a fresh RoboSats,
  HodlHodl, Mostro or Bisq status, so a dispute opened on the venue after the last
  healthcheck isn't visible yet. This needs a new read endpoint per venue.
- **No trade chat transcript and no fiat-controller payment events** are exposed yet.
- **No status history.** The `transactions` row holds only the current state. A
  `transaction_events` table would let the agent (and you) rebuild the timeline.
- **No write tools.** These are planned as propose-only actions that a human approves.

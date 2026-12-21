-- Atomic idempotency gate for general (non-RoboSats, non-Bisq) tradeflow
-- execution. The API requires one client-generated key per confirmed trade;
-- TradeFlow claims it before the spot buy and binds it to the Started row.
-- A retried key returns the existing transaction instead of replaying
-- spot+hedge+withdrawal, and an in-flight key is a 409, never a second trade.
CREATE TABLE IF NOT EXISTS tradeflow_idempotency_keys (
    key TEXT PRIMARY KEY,
    transaction_id BIGINT UNIQUE REFERENCES transactions(id) ON DELETE SET NULL,
    quote_id UUID REFERENCES execution_quotes(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS tradeflow_idempotency_keys_tx_idx
    ON tradeflow_idempotency_keys (transaction_id);

-- compat: backward-compatible
-- rollback: the previous release ignores this table; general tradeflow keeps its old always-create-row behavior until the new controller is deployed.

-- Monetary values in the evidence are integer EUR cents. Historical zeroes
-- have no receipt and must never be treated as reconciled.
ALTER TABLE transactions
    ADD COLUMN IF NOT EXISTS realized_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS realized_settlement JSONB;

CREATE UNIQUE INDEX IF NOT EXISTS transactions_settlement_reference
    ON transactions ((realized_settlement->>'reference')) WHERE realized_at IS NOT NULL;

-- compat: backward-compatible
-- rollback: older workers ignore the new nullable fields. Leave them in place
-- to retain operator evidence and keep the original receipt references unique.

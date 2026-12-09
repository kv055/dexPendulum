-- Binds a local receiving payment method to the HodlHodl payment-method
-- instruction (our payout details stored on HodlHodl) used when taking a
-- HodlHodl buy offer. Without this, the taker would have to guess which saved
-- instruction to send to the buyer.
CREATE TABLE IF NOT EXISTS hodlhodl_payment_instruction_mappings (
    id BIGSERIAL PRIMARY KEY,
    local_account_id BIGINT NOT NULL REFERENCES accounts(id),
    payment_method_name TEXT NOT NULL,
    hodlhodl_instruction_id TEXT NOT NULL,
    hodlhodl_payment_method_id TEXT NOT NULL DEFAULT '',
    hodlhodl_instruction_name TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (local_account_id, payment_method_name)
);

-- compat: backward-compatible
-- rollback: the previous release never reads or writes this new table, so its
-- queries are unchanged. It still takes HodlHodl offers with the first saved
-- instruction, as before this release.

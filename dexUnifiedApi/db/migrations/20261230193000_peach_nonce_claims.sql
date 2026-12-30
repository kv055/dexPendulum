-- A MuSig2 secret nonce that signs two different messages reveals the seller's
-- escrow key. Each nonce is bound here to the one session it may sign, before
-- it signs, so the binding survives restarts and is shared by all workers.
-- Rows are never updated or deleted. They hold public values only.
CREATE TABLE IF NOT EXISTS peach_nonce_claims (
    seller_public_nonce TEXT PRIMARY KEY,
    buyer_public_nonce TEXT NOT NULL,
    message_hash TEXT NOT NULL,
    claimed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- compat: backward-compatible
-- rollback: The previous release never reads this table. Keep the rows, they
-- still protect the recorded nonces when the newer release returns.

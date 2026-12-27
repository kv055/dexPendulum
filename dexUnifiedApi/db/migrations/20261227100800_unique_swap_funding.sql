-- A reservation belongs to one trade. Prepared quotes can be abandoned, but
-- once a wallet broadcast is possible, even a settled/refunded swap must bar
-- a second send on the same reservation. Preserve historical duplicates for
-- operator review by failing the migration instead of deleting evidence.
CREATE UNIQUE INDEX IF NOT EXISTS idx_submarine_swaps_funding_reservation
    ON submarine_swaps (reservation_id)
    WHERE reservation_id <> '' AND (state <> 'prepared' OR lockup_txid <> '');

-- compat: backward-compatible
-- rollback: Previous workers can read all swap records and fund a new reservation.
-- Keep the index to prevent duplicate lockups during a rollback.

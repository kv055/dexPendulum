-- Store each offer's fiat limits to the cent. fiat_min / fiat_max are BIGINT
-- and the snapshot worker truncates into them, so a Hodl Hodl offer of 1 BTC
-- at 47729.94 EUR is stored with fiat_max 47729 and its own full size reads as
-- above its maximum. For BTC-denominated offers (Bisq 1, Peach) the exact
-- columns hold the conversion at the snapshot's price, rounded to the cent.
--
-- Expand only: the snapshot worker keeps writing the truncated integers to
-- fiat_min / fiat_max, and readers prefer the exact column when it is set,
-- falling back to the integer for rows written before this migration.
ALTER TABLE offers ADD COLUMN IF NOT EXISTS fiat_min_exact NUMERIC(20, 2);
ALTER TABLE offers ADD COLUMN IF NOT EXISTS fiat_max_exact NUMERIC(20, 2);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'offers'::regclass
          AND conname = 'offers_fiat_exact_limits_check'
    ) THEN
        ALTER TABLE offers ADD CONSTRAINT offers_fiat_exact_limits_check CHECK (
            (fiat_min_exact IS NULL OR fiat_min_exact >= 0)
            AND (fiat_max_exact IS NULL OR fiat_max_exact >= 0)
            AND (fiat_min_exact IS NULL OR fiat_max_exact IS NULL OR fiat_max_exact >= fiat_min_exact)
        ) NOT VALID;
    END IF;
END $$;

-- compat: backward-compatible
-- rollback: the previous release neither reads nor writes the new nullable
-- columns, and fiat_min / fiat_max keep their BIGINT type and truncated values,
-- so its queries and scans are unchanged. Rows it writes leave the exact
-- columns NULL, which this release reads as "fall back to the integer".

-- dexMmController was renamed to dexTakerController, so the DEXMM webhook
-- column becomes dextaker_webhook_url. Expand step: add the new column and
-- copy the current value; dexmm_webhook_url is dropped by a later release.
ALTER TABLE telegram_settings
    ADD COLUMN IF NOT EXISTS dextaker_webhook_url TEXT NOT NULL DEFAULT '';

UPDATE telegram_settings
SET dextaker_webhook_url = dexmm_webhook_url
WHERE dextaker_webhook_url = '' AND dexmm_webhook_url <> '';

-- compat: backward-compatible
-- rollback: the previous release still reads and writes dexmm_webhook_url,
-- which is kept unchanged; it never selects the new column.

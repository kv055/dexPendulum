-- Contract step of the mm-controller -> taker-controller rename. The expand
-- migration 20261209120000_dextaker_webhook_url.sql added and backfilled
-- dextaker_webhook_url; since that release nothing reads or writes
-- dexmm_webhook_url any more.
ALTER TABLE telegram_settings DROP COLUMN IF EXISTS dexmm_webhook_url;

-- contract: 20261209120000_dextaker_webhook_url.sql
-- compat: backward-compatible
-- rollback: the previous release (PR #112 and later) only uses
-- dextaker_webhook_url and never selects dexmm_webhook_url.

-- telegram_update_offsets stores the next getUpdates offset per bot so the
-- taker-controller's update poller (used when no public webhook is configured)
-- neither replays handled button presses nor loses unhandled ones across
-- restarts. Keyed by the numeric bot id from the token, so a new bot starts
-- fresh. Expand-only: a new table nobody else reads.
CREATE TABLE IF NOT EXISTS telegram_update_offsets (
    bot_id      BIGINT PRIMARY KEY,
    next_offset BIGINT NOT NULL DEFAULT 0,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- compat: backward-compatible
-- rollback: the previous release never reads or writes this table; it only
-- loses the poller, which it never had.

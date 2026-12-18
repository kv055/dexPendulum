-- Operator switch for the taker pre-trade gate: when FALSE the "Payment
-- notification channels" check becomes a non-blocking warning and fiat
-- arrival is confirmed manually from the dashboard. Defaults to TRUE so
-- existing deployments keep blocking on silent notification channels.
-- It is not part of the routing tuple, so bump_transactional_routing_version
-- leaves config_version untouched when it changes.
ALTER TABLE transactional_liquidity_settings
    ADD COLUMN IF NOT EXISTS require_payment_notifications BOOLEAN NOT NULL DEFAULT TRUE;

-- compat: backward-compatible
-- rollback: the previous release never selects or writes this column, and its
-- inserts get the DEFAULT; the pre-trade check then blocks as before.

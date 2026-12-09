-- Mostro trades send our payment details through the trade chat, and the
-- pre-trade check requires a saved Mostro chat template. The original check
-- only allowed RoboSats and Bisq 2, so a Mostro template could never be saved.
ALTER TABLE payment_method_chat_templates
    DROP CONSTRAINT IF EXISTS payment_method_chat_templates_exchange_allowed_check;
ALTER TABLE payment_method_chat_templates
    ADD CONSTRAINT payment_method_chat_templates_exchange_allowed_check
    CHECK (exchange IN ('robosats', 'bisq2', 'mostro'));

-- compat: backward-compatible
-- rollback: the check only widens. The previous release writes RoboSats and
-- Bisq 2 templates, which still pass; it ignores any Mostro rows.

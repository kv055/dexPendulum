-- Every BTC release now requires explicit operator verification against the
-- provider account. Agreeing push/email notifications from the wrong sender
-- previously auto-released; they now escalate with operator_verification.
ALTER TABLE IF EXISTS fiat_payment_confirmation_requests
    DROP CONSTRAINT IF EXISTS fiat_payment_confirmation_requests_reason_check;
ALTER TABLE IF EXISTS fiat_payment_confirmation_requests
    ADD CONSTRAINT fiat_payment_confirmation_requests_reason_check
    CHECK (reason IN ('single_channel','channel_mismatch','user_selection','operator_verification'));

-- compat: backward-compatible
-- rollback: the previous release never writes operator_verification, so its
-- inserts still satisfy the old check. Rows written with the new reason keep
-- the operator in the loop; rolling back leaves them pending for the new
-- release to handle.

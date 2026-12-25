-- Per-CEX operator-selected futures hedge instrument override (e.g. BTCUSDC
-- on Binance Futures for EEA/MiCA accounts, or PF_XBTEUR on Kraken Futures).
-- NULL leaves the venue on its built-in default (BTCUSDT / PF_XBTUSD / BTC-PERP).
ALTER TABLE mm_cex_provider_policies
    ADD COLUMN IF NOT EXISTS hedge_instrument TEXT;

-- compat: backward-compatible
-- rollback: the previous release ignores hedge_instrument and continues using each venue's built-in default futures instrument.

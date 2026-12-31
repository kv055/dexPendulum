-- The Accounts page takes any name for a bank or a wallet address and offers
-- Peach as a DEX, but accounts.provider only accepted a fixed list without
-- Peach: the account_provider enum on new databases, a CHECK on older ones.
-- Make the column text everywhere, keep the list for all other categories and
-- add Peach. Older databases also lacked the 'Wallet addresses' category.
-- A database without any list accepts these names already and is left alone.
DO $$
DECLARE
    has_enum BOOLEAN;
BEGIN
    IF to_regclass('accounts') IS NULL THEN
        RETURN;
    END IF;

    SELECT a.atttypid = to_regtype('account_provider') INTO has_enum
    FROM pg_attribute a
    WHERE a.attrelid = 'accounts'::regclass AND a.attname = 'provider' AND NOT a.attisdropped;

    IF has_enum THEN
        ALTER TABLE accounts ALTER COLUMN provider TYPE TEXT USING provider::text;
    END IF;

    IF has_enum OR EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'accounts'::regclass AND conname = 'accounts_provider_allowed_check'
    ) THEN
        ALTER TABLE accounts DROP CONSTRAINT IF EXISTS accounts_provider_allowed_check;
        ALTER TABLE accounts ADD CONSTRAINT accounts_provider_allowed_check CHECK (
            COALESCE(category::text, '') IN ('Bank', 'Wallet addresses')
            OR provider IN (
                'WISE', 'PayPal', 'Revolut', 'N26',
                'Robosats', 'Bisq', 'Bisq2', 'HodlHodl', 'Peach',
                'Kraken', 'Coinbase', 'Bitstamp', 'Binance', 'ByBit', 'KuCoin', 'Huobi',
                'LND wallet'
            )
        );
    END IF;

    IF EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'accounts'::regclass AND conname = 'accounts_category_allowed_check'
    ) THEN
        ALTER TABLE accounts DROP CONSTRAINT accounts_category_allowed_check;
        ALTER TABLE accounts ADD CONSTRAINT accounts_category_allowed_check CHECK (
            category IS NULL
            OR category::text IN ('Fiat Transmitter', 'DEX', 'CEX', 'Bank', 'Wallet addresses')
        );
    END IF;
END $$;

-- compat: backward-compatible
-- rollback: every value the previous release writes is still accepted, and it
-- already runs against text provider columns on the older databases.

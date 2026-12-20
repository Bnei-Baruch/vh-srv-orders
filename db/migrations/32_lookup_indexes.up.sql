BEGIN;
-- Lookups by order, account, member key and email had no index, so each one
-- scanned its whole table. On a copy of the production data one billing run
-- read about 4 billion rows this way; its flag step took 62 s instead of 7 s.
-- Each index builds in well under a second at today's sizes, holding back
-- writes to its table only that long.
CREATE INDEX IF NOT EXISTS orders_account_id ON orders ("AccountID");
CREATE INDEX IF NOT EXISTS orders_userkey ON orders (userkey);
CREATE INDEX IF NOT EXISTS accounts_email_lower ON accounts (LOWER("Email"));
CREATE INDEX IF NOT EXISTS payments_order_id ON payments ("OrderID");
CREATE INDEX IF NOT EXISTS payments_pelecard_payment_id ON payments_pelecard (payment_id);
COMMIT;

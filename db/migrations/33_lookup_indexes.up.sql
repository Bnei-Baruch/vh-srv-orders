BEGIN;
-- Lookups by order, account and email had no index, so each one
-- scanned its whole table. On a copy of the production data, the flag step's
-- per-account lookups (one query for each of ~7,500 accounts) took 30 s
-- instead of under 0.1 s.
-- Each index builds in well under a second at today's sizes, holding back
-- writes to its table only that long.
CREATE INDEX IF NOT EXISTS orders_account_id ON orders ("AccountID");
CREATE INDEX IF NOT EXISTS accounts_email_lower ON accounts (LOWER("Email"));
CREATE INDEX IF NOT EXISTS payments_order_id ON payments ("OrderID");
CREATE INDEX IF NOT EXISTS payments_pelecard_payment_id ON payments_pelecard (payment_id);
COMMIT;

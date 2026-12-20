BEGIN;
DROP INDEX IF EXISTS payments_pelecard_payment_id;
DROP INDEX IF EXISTS payments_order_id;
DROP INDEX IF EXISTS accounts_email_lower;
DROP INDEX IF EXISTS orders_userkey;
DROP INDEX IF EXISTS orders_account_id;
COMMIT;

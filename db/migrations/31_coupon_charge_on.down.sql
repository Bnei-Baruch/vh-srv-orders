BEGIN;
DROP INDEX orders_one_scheduled_per_account;
ALTER TABLE coupons DROP COLUMN charge_on;
COMMIT;

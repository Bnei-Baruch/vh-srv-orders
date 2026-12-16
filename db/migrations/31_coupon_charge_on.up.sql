BEGIN;
-- Pay-at-course-end coupons: the redeemer saves a card now and is first
-- charged on this day; NULL keeps the usual pay-at-checkout coupon.
ALTER TABLE coupons ADD COLUMN charge_on TIMESTAMPTZ;
-- One waiting order per account: a second one would be charged twice.
CREATE UNIQUE INDEX orders_one_scheduled_per_account
    ON orders ("AccountID") WHERE "Status" = 'scheduled' AND deleted_at IS NULL;
COMMIT;

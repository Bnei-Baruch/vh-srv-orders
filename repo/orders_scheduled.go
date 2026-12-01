package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/events"
)

// memberOrderSQL matches a recurring membership order m that the monthly run
// charges; callers add which account.
const memberOrderSQL = `SELECT 1 FROM orders m WHERE m."Type" = '` + common.OrderTypeRecurring +
	`' AND m."ProductType" = '` + common.ProductTypeGlobalMembership +
	`' AND m."Status" IN ('` + common.OrderStatusPaid + `', '` + common.OrderStatusNoSuccess +
	`') AND m.deleted_at IS NULL`

// hasRecurringMembershipSQL: is the user ($1 = keycloak id) such a member?
const hasRecurringMembershipSQL = `SELECT EXISTS (` + memberOrderSQL +
	` AND m."AccountID" = (SELECT id FROM accounts WHERE "UserKey" = $1))`

// refuseMember scans hasRecurringMembershipSQL: a member the monthly run
// already charges must not get a second order.
func refuseMember(row pgx.Row) error {
	var member bool
	if err := row.Scan(&member); err != nil {
		return fmt.Errorf("membership check: %w", err)
	}
	if member {
		return common.ErrCouponActiveMember
	}
	return nil
}

// courseRedemptionSQL matches the member's active redemption of the coupon
// whose charge day is order s's starting date.
const courseRedemptionSQL = `SELECT 1 FROM accounts a
	JOIN coupon_redemptions r ON r.keycloak_id = a."UserKey" AND r.revoked_at IS NULL
	JOIN coupons c ON c.id = r.coupon_id
	WHERE a.id = s."AccountID" AND c.charge_on = s.starting_date`

// CreateScheduledOrder creates the order a pay-at-course-end coupon promises:
// a recurring membership in Status scheduled, starting on the coupon's charge
// day and charged by `billing charge-scheduled` only then. The caller saves a
// card on it next. A repeated call returns the open scheduled order, moved to
// the current coupon's charge day.
func (o *OrdersDB) CreateScheduledOrder(ctx context.Context, req RequestOrder) (*Order, error) {
	keycloakID := req.UserKey.String
	var chargeOn time.Time
	err := o.pool.QueryRow(ctx,
		`SELECT c.charge_on FROM coupon_redemptions r JOIN coupons c ON c.id = r.coupon_id
		 WHERE r.keycloak_id = $1 AND r.revoked_at IS NULL AND c.enabled AND c.charge_on > now()
		 ORDER BY c.charge_on LIMIT 1`, keycloakID).Scan(&chargeOn)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, common.ErrNoScheduledCoupon
	}
	if err != nil {
		return nil, fmt.Errorf("o.pool.QueryRow [charge_on]: %w", err)
	}

	if err := refuseMember(o.pool.QueryRow(ctx, hasRecurringMembershipSQL, keycloakID)); err != nil {
		return nil, err
	}

	req.Type = null.StringFrom(common.OrderTypeRecurring)
	req.ProductType = null.StringFrom(common.ProductTypeGlobalMembership)
	if !req.Amount.Valid { // the page's preview price; the charge day resolves the real one
		req.Amount = null.Float64From(0)
	}
	order, err := o.createOrderForRequest(ctx, req, common.OrderStatusScheduled, null.TimeFrom(chargeOn))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // already registered
		return o.rescheduleOpenOrder(ctx, keycloakID, chargeOn)
	}
	return order, err
}

// rescheduleOpenOrder moves the user's open scheduled order to chargeOn, so a
// leftover from an earlier course is not charged on that course's past day.
// A card checked against another day is dropped, so the page saves one again.
func (o *OrdersDB) rescheduleOpenOrder(ctx context.Context, keycloakID string, chargeOn time.Time) (*Order, error) {
	var id uint
	if err := o.pool.QueryRow(ctx,
		`UPDATE orders o SET starting_date = $3, updated_at = now(),
			card_details_id = CASE WHEN o.starting_date = $3 THEN o.card_details_id END
		 FROM accounts a
		 WHERE a.id = o."AccountID" AND a."UserKey" = $1 AND o."Status" = $2 AND o.deleted_at IS NULL
		 RETURNING o.id`,
		keycloakID, common.OrderStatusScheduled, chargeOn).Scan(&id); err != nil {
		return nil, fmt.Errorf("o.pool.QueryRow [reschedule]: %w", err)
	}
	o.emitEvent(ctx, events.TypeUpdateOrder, map[string]interface{}{"order_id": id})
	return o.GetOrderByID(ctx, id)
}

// scheduledRetryDays is how long a declined first charge is retried daily.
const scheduledRetryDays = 14

// CloseStaleScheduledOrders closes due scheduled orders that must never be
// charged: the member meanwhile bought a membership the monthly run charges,
// the course redemption was revoked, no card was saved by the charge day, or
// the card kept declining for scheduledRetryDays. Merely skipped, such an
// order would be charged the day that membership ends. The last two give
// their coupon slot back; a member keeps the coupon on their own order.
func (o *OrdersDB) CloseStaleScheduledOrders(ctx context.Context) ([]uint, error) {
	rows, err := o.pool.Query(ctx,
		`WITH closed AS (
			UPDATE orders s SET "Status" = $2, updated_at = now()
			WHERE s."Status" = $1 AND s.starting_date <= now() AND s.deleted_at IS NULL
				AND (EXISTS (`+memberOrderSQL+` AND m."AccountID" = s."AccountID")
					OR NOT EXISTS (`+courseRedemptionSQL+`)
					OR s.card_details_id IS NULL
					OR s.starting_date <= now() - make_interval(days => $3))
			RETURNING s.id, s."AccountID", s.starting_date
		), revoked AS (
			UPDATE coupon_redemptions r SET revoked_at = now()
			FROM closed s, accounts a, coupons c
			WHERE a.id = s."AccountID" AND r.keycloak_id = a."UserKey" AND r.revoked_at IS NULL
				AND c.id = r.coupon_id AND c.charge_on = s.starting_date
				AND NOT EXISTS (`+memberOrderSQL+` AND m."AccountID" = s."AccountID")
		)
		SELECT id FROM closed`,
		common.OrderStatusScheduled, common.OrderStatusScheduledCancelled, scheduledRetryDays)
	if err != nil {
		return nil, fmt.Errorf("o.pool.Query: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uint])
	for _, id := range ids {
		o.emitEvent(ctx, events.TypeUpdateOrder, map[string]interface{}{"order_id": id})
	}
	return ids, err
}

// GetScheduledOrderIDsDue lists the scheduled orders whose charge day has come
// and that have a card to charge.
func (o *OrdersDB) GetScheduledOrderIDsDue(ctx context.Context) ([]uint, error) {
	rows, err := o.pool.Query(ctx,
		`SELECT id FROM orders
		 WHERE "Status" = $1 AND starting_date <= now()
			AND card_details_id IS NOT NULL AND deleted_at IS NULL
		 ORDER BY id`, common.OrderStatusScheduled)
	if err != nil {
		return nil, fmt.Errorf("o.pool.Query: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[uint])
}

// CancelScheduledOrder withdraws a registration before its first charge: the
// order leaves scheduled, its card is switched off and the pay-at-course-end
// redemption is revoked. Only a scheduled order can be cancelled this way, not
// while a charge on it is in flight, and only by its member (userKey) or, with
// userKey "", by staff.
func (o *OrdersDB) CancelScheduledOrder(ctx context.Context, orderID int, userKey string) error {
	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("o.pool.Begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var cardID null.Int
	var keycloakID null.String
	var chargeOn time.Time
	err = tx.QueryRow(ctx,
		`UPDATE orders o SET "Status" = $2, updated_at = now() FROM accounts a
		 WHERE o.id = $1 AND o."Status" = $3 AND a.id = o."AccountID"
			AND ($4 = '' OR a."UserKey" = $4)
			AND NOT EXISTS (SELECT 1 FROM payments p WHERE p."OrderID" = o.id AND p."PaymentStatus" = $5)
		 RETURNING o.card_details_id, a."UserKey", o.starting_date`,
		orderID, common.OrderStatusScheduledCancelled, common.OrderStatusScheduled, userKey,
		common.PaymentStatusPending).Scan(&cardID, &keycloakID, &chargeOn)
	if errors.Is(err, pgx.ErrNoRows) {
		return common.ErrNoRowsAffected
	}
	if err != nil {
		return fmt.Errorf("tx.QueryRow [order]: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE card_details SET active = false WHERE id = $1`, cardID); err != nil {
		return fmt.Errorf("tx.Exec [card]: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE coupon_redemptions r SET revoked_at = now() FROM coupons c
		 WHERE c.id = r.coupon_id AND c.charge_on = $2
			AND r.keycloak_id = $1 AND r.revoked_at IS NULL`, keycloakID, chargeOn); err != nil {
		return fmt.Errorf("tx.Exec [redemption]: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("tx.Commit: %w", err)
	}
	o.emitEvent(ctx, events.TypeUpdateOrder, map[string]interface{}{"order_id": orderID})
	return nil
}

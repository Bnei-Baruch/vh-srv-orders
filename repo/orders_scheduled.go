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

// memberOrderSQL matches a membership order m of a member who already pays: a
// recurring one the monthly run still collects (paid, or declined only lately:
// a long-declining one is a former member), or a paid manual one whose months
// have not ended (vh-srv-profile sets its starting_date). Like profile, it looks
// at every account with the member's email; see memberOfAccountSQL.
const memberOrderSQL = `SELECT 1 FROM orders m WHERE m."ProductType" = '` + common.ProductTypeGlobalMembership +
	`' AND m.deleted_at IS NULL AND ((m."Type" = '` + common.OrderTypeRecurring +
	`' AND (m."Status" = '` + common.OrderStatusPaid + `' OR (m."Status" = '` + common.OrderStatusNoSuccess +
	`' AND m."PaymentDate" > now() - interval '2 months'))) OR (m."Type" = '` + common.OrderTypeRegular +
	`' AND m."Status" = '` + common.OrderStatusPaid +
	`' AND COALESCE(m.starting_date, m."PaymentDate") + make_interval(months => GREATEST(m.quantity, 1)) > now()))`

// memberOfAccountSQL matches memberOrderSQL for the member of account acc (an
// SQL expression): on any account sharing its email, as profile evaluates membership.
// Linked spouses are not told apart: none share an email (0 of 82 on prod, 12-09).
func memberOfAccountSQL(acc string) string {
	return memberOrderSQL + ` AND m."AccountID" IN (SELECT b.id FROM accounts b JOIN accounts x ON x.id = ` + acc +
		` AND (b.id = x.id OR LOWER(b."Email") = LOWER(NULLIF(x."Email", ''))))`
}

// unsettledChargeSQL matches a pending payment of order s: its card may have
// been charged (charge_success_db_fail), so it waits for billing reconcile.
const unsettledChargeSQL = `SELECT 1 FROM payments p WHERE p."OrderID" = s.id AND p."PaymentStatus" = '` +
	common.PaymentStatusPending + `'`

// helphaverSQL matches an active helphaver grant of order s's member.
const helphaverSQL = `SELECT 1 FROM hh_grants g JOIN accounts a ON g.keycloak_id = a."UserKey"
	WHERE a.id = s."AccountID" AND g.start_date <= now() AND g.end_date > now()`

// courseRedemptionSQL matches the member's redemption of the coupon whose
// charge day is order s's starting date, while its coupon months last: the
// order is only ever charged the coupon price.
const courseRedemptionSQL = `SELECT 1 FROM accounts a
	JOIN coupon_redemptions r ON r.keycloak_id = a."UserKey" AND r.revoked_at IS NULL
	JOIN coupons c ON c.id = r.coupon_id
	WHERE a.id = s."AccountID" AND c.charge_on = s.starting_date AND c.enabled AND now() < r.benefit_end`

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

	// A member the monthly run already charges gets the coupon on that order. A
	// first registration has no account with this key yet: its email still counts.
	var member bool
	if err := o.pool.QueryRow(ctx, `SELECT EXISTS (`+
		memberOfAccountSQL(`(SELECT id FROM accounts WHERE "UserKey" = $1)`)+`) OR EXISTS (`+memberOrderSQL+
		` AND m."AccountID" IN (SELECT id FROM accounts WHERE LOWER("Email") = LOWER(NULLIF($2, ''))))`,
		keycloakID, req.Email.String).Scan(&member); err != nil {
		return nil, fmt.Errorf("o.pool.QueryRow [member]: %w", err)
	}
	if member {
		return nil, common.ErrCouponActiveMember
	}

	req.Type = null.StringFrom(common.OrderTypeRecurring)
	req.ProductType = null.StringFrom(common.ProductTypeGlobalMembership)
	if !req.Amount.Valid { // the page's preview price; the charge day resolves the real one
		req.Amount = null.Float64From(0)
	}
	order, err := o.createOrderForRequest(ctx, req, common.OrderStatusScheduled, null.TimeFrom(chargeOn))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // already registered
		order, err = o.rescheduleOpenOrder(ctx, keycloakID, chargeOn)
		if errors.Is(err, pgx.ErrNoRows) { // it was just cancelled or closed: register anew
			return o.createOrderForRequest(ctx, req, common.OrderStatusScheduled, null.TimeFrom(chargeOn))
		}
	}
	return order, err
}

// rescheduleOpenOrder moves the user's open scheduled order to chargeOn, so a
// leftover from an earlier course is not charged on that course's day. A card
// checked against another day is dropped (left active: no order uses it), so
// the page saves one again. A due order, which charge-scheduled may be
// charging or retrying, stays as it is.
func (o *OrdersDB) rescheduleOpenOrder(ctx context.Context, keycloakID string, chargeOn time.Time) (*Order, error) {
	var id uint
	if err := o.pool.QueryRow(ctx,
		`UPDATE orders o SET updated_at = now(),
			starting_date = CASE WHEN o.starting_date > now() THEN $3 ELSE o.starting_date END,
			card_details_id = CASE WHEN o.starting_date > now() AND o.starting_date <> $3 THEN NULL
				ELSE o.card_details_id END
		 FROM accounts a
		 WHERE a.id = o."AccountID" AND a."UserKey" = $1 AND o."Status" = $2 AND o.deleted_at IS NULL
		 RETURNING o.id`,
		keycloakID, common.OrderStatusScheduled, chargeOn).Scan(&id); err != nil {
		return nil, fmt.Errorf("o.pool.QueryRow [reschedule]: %w", err)
	}
	o.emitEvent(ctx, events.TypeUpdateOrder, map[string]interface{}{"order_id": id})
	return o.GetOrderByID(ctx, id)
}

// CloseStaleScheduledOrders closes due scheduled orders that must never be
// charged: the member meanwhile bought a membership the monthly run charges,
// or became a helphaver (who can't take such a coupon, and would lose the
// grant to the payment), the course redemption was revoked or its coupon months
// ended (a retry would charge the full price), no card was saved by the charge day, or
// the card kept declining for common.ScheduledRetryDays. Merely skipped, such an
// order would be charged the day that membership ends. Their cards are
// switched off, as on a cancel.
func (o *OrdersDB) CloseStaleScheduledOrders(ctx context.Context) ([]uint, error) {
	rows, err := o.pool.Query(ctx,
		`WITH closed AS (
			UPDATE orders s SET "Status" = $2, updated_at = now()
			WHERE s."Status" = $1 AND s.starting_date <= now() AND s.deleted_at IS NULL
				AND NOT EXISTS (`+unsettledChargeSQL+`)
				AND (EXISTS (`+memberOfAccountSQL(`s."AccountID"`)+`)
					OR EXISTS (`+helphaverSQL+`)
					OR NOT EXISTS (`+courseRedemptionSQL+`)
					OR s.card_details_id IS NULL
					OR s.starting_date <= now() - make_interval(days => $3))
			RETURNING s.id, s.card_details_id
		), card_off AS (
			UPDATE card_details d SET active = false FROM closed WHERE d.id = closed.card_details_id
		)
		SELECT id FROM closed`,
		common.OrderStatusScheduled, common.OrderStatusScheduledCancelled, common.ScheduledRetryDays)
	if err != nil {
		return nil, fmt.Errorf("o.pool.Query: %w", err)
	}
	ids, err := collectIDs(rows)
	for _, id := range ids {
		o.emitEvent(ctx, events.TypeUpdateOrder, map[string]interface{}{"order_id": id})
	}
	return ids, err
}

// GetScheduledOrderIDsDue lists the scheduled orders whose charge day has come
// and that have a card to charge, and no unsettled charge.
func (o *OrdersDB) GetScheduledOrderIDsDue(ctx context.Context) ([]uint, error) {
	rows, err := o.pool.Query(ctx,
		`SELECT id FROM orders s
		 WHERE "Status" = $1 AND starting_date <= now()
			AND card_details_id IS NOT NULL AND deleted_at IS NULL
			AND NOT EXISTS (`+unsettledChargeSQL+`)
		 ORDER BY id`, common.OrderStatusScheduled)
	if err != nil {
		return nil, fmt.Errorf("o.pool.Query: %w", err)
	}
	return collectIDs(rows)
}

// GetBlockedScheduledOrderIDs lists due scheduled orders held back by a pending
// payment from an earlier run: its card may have been charged, so only staff
// can settle it (check Pelecard, then reconcile or fail the payment).
func (o *OrdersDB) GetBlockedScheduledOrderIDs(ctx context.Context) ([]uint, error) {
	rows, err := o.pool.Query(ctx,
		`SELECT id FROM orders s WHERE "Status" = $1 AND starting_date <= now() AND deleted_at IS NULL
			AND EXISTS (`+unsettledChargeSQL+`) ORDER BY id`, common.OrderStatusScheduled)
	if err != nil {
		return nil, fmt.Errorf("o.pool.Query: %w", err)
	}
	return collectIDs(rows)
}

// CancelScheduledOrder withdraws a registration, in its retry days too: the
// order leaves scheduled and its card is switched off. The redemption stays,
// so the member may register again before the charge day. One with an
// unsettled charge is refused (common.ErrScheduledUnsettled). Only its member
// (userKey) or, with userKey "", staff may cancel it.
func (o *OrdersDB) CancelScheduledOrder(ctx context.Context, orderID int, userKey string) error {
	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("o.pool.Begin: %w", err)
	}
	defer tx.Rollback(ctx)
	// Waits out a payment being created for the order (CreateRenewalPayment), so the next statement sees it.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM orders WHERE id = $1 FOR UPDATE`, orderID); err != nil {
		return fmt.Errorf("tx.Exec [lock]: %w", err)
	}
	var unsettled bool
	err = tx.QueryRow(ctx,
		`WITH target AS (
			SELECT s.id, EXISTS (`+unsettledChargeSQL+`) AS unsettled FROM orders s JOIN accounts a ON a.id = s."AccountID"
			WHERE s.id = $1 AND s."Status" = $3 AND ($4 = '' OR a."UserKey" = $4)
		), cancelled AS (
			UPDATE orders s SET "Status" = $2, updated_at = now() FROM target t WHERE s.id = t.id AND NOT t.unsettled
			RETURNING s.card_details_id
		), card_off AS (
			UPDATE card_details d SET active = false FROM cancelled WHERE d.id = cancelled.card_details_id
		)
		SELECT unsettled FROM target`,
		orderID, common.OrderStatusScheduledCancelled, common.OrderStatusScheduled, userKey).Scan(&unsettled)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return common.ErrNoRowsAffected
	case err != nil:
		return fmt.Errorf("tx.QueryRow: %w", err)
	case unsettled:
		return common.ErrScheduledUnsettled
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("tx.Commit: %w", err)
	}
	o.emitEvent(ctx, events.TypeUpdateOrder, map[string]interface{}{"order_id": orderID})
	return nil
}

// collectIDs reads a query's id column; on an error it keeps the ids read so far.
func collectIDs(rows pgx.Rows) ([]uint, error) {
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uint])
	if err != nil {
		return ids, fmt.Errorf("pgx.CollectRows: %w", err)
	}
	return ids, nil
}

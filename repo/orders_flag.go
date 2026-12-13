package repo

import (
	"context"
	"fmt"
	"time"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
)

func (o *OrdersDB) FlagOrdersToRenew(ctx context.Context, month int64, year int64) (int64, error) {
	// Select all unique individuals who have an active renewable order.
	// userkey is NULL until UpdateOrdersUserKeyFromAccounts copies it from the
	// account, and for orders with no account; such rows identify nobody, and
	// their group scanned a nil key that the per-user query dereferenced.
	qOPotentialStr := `
	select userkey, count(userkey) as qt
	from orders where ("Status" = 'paid' or "Status" = 'nosuccess')
	and "ProductType" = 'globalmembership'
	and userkey is not null
	group by userkey
	order by qt desc
	`

	rows, err := o.pool.Query(ctx, qOPotentialStr)
	if err != nil {
		return 0, fmt.Errorf("o.pool.Query [potential]: %w", err)
	}
	defer rows.Close()

	type qOPotential struct {
		Userkey *string
		Qt      *int64
	}

	var aOPotential qOPotential
	var counter int64 = 0
	for rows.Next() {
		err := rows.Scan(&aOPotential.Userkey, &aOPotential.Qt)
		if err != nil {
			return 0, fmt.Errorf("rows.Scan [potential]: %w", err)
		}

		qOSelectStr := `
		select id, "Type", "PaymentDate" from orders
		where userkey = $1
		and ("Status"='paid' or "Status"='nosuccess')
		and "ProductType" = 'globalmembership'
		order by "PaymentDate" desc
		limit 1
		`

		oselected, err := o.pool.Query(ctx, qOSelectStr, *aOPotential.Userkey)
		if err != nil {
			return 0, fmt.Errorf("o.pool.Query [selected]: %w", err)
		}
		defer oselected.Close()

		for oselected.Next() {
			var aOSelect Order
			err := oselected.Scan(&aOSelect.ID, &aOSelect.Type, &aOSelect.PaymentDate)
			if err != nil {
				return counter, fmt.Errorf("rows.Scan [selected]: %w", err)
			}

			// Check if payment date is in or after the billing month
			paymentDate := aOSelect.PaymentDate.Time
			billingDate := time.Date(int(year), time.Month(month), 1, 0, 0, 0, 0, time.UTC)
			if !paymentDate.Before(billingDate) {
				continue
			}

			// we skip regular here instead of in the query for a reason.
			// Mostly for cases where the last order is regular but a user still has previous non-cancelled  recurring orders.
			if aOSelect.Type.String == "regular" {
				continue
			}

			// if not this month and not regular, go ahead
			err = o.FlagOrder(ctx, aOSelect.ID, common.OrderFlagToRenew)
			if err != nil {
				return counter, fmt.Errorf("o.FlagOrder: %w", err)
			}

			counter++
		}

		if err := oselected.Err(); err != nil {
			return counter, fmt.Errorf("rows.Err [selected]: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		return counter, fmt.Errorf("rows.Err [potential]: %w", err)
	}

	return counter, nil
}

func (o *OrdersDB) FlagDuplicateOrders(ctx context.Context, ProductType string) (int, error) {
	req := `select "AccountID" as id, count(*) as "duplicate" 
from orders where "Status" = 'paid' 
group by "AccountID" 
having count(*) > 1
order by duplicate desc`

	rows, err := o.pool.Query(ctx, req)
	if err != nil {
		return 0, fmt.Errorf("o.pool.Query: %w", err)
	}
	defer rows.Close()

	var count int
	var id int
	count = 0
	var b int
	for rows.Next() {
		if err := rows.Scan(&id, &b); err != nil {
			return 0, fmt.Errorf("rows.Scan: %w", err)
		}

		if _, err := o.flagOrdersByAccountID(ctx, id, common.OrderFlagDuplicate); err != nil {
			return 0, fmt.Errorf("o.flagOrdersByAccountID: %w", err)
		}

		count++
	}

	return count, nil
}

func (o *OrdersDB) flagOrdersByAccountID(ctx context.Context, aid int, flag string) (int, error) {
	req := `select id from orders where "AccountID" = $1 and "Status" = 'paid'`
	rows, err := o.pool.Query(ctx, req, aid)
	if err != nil {
		return 0, fmt.Errorf("o.pool.Query: %w", err)
	}
	defer rows.Close()

	var count int
	var id int
	count = 0
	for rows.Next() {
		if err := rows.Scan(&id); err != nil {
			return 0, fmt.Errorf("rows.Scan: %w", err)
		}

		if err := o.FlagOrder(ctx, id, flag); err != nil {
			return 0, fmt.Errorf("o.FlagOrder: %w", err)
		}

		count++
	}
	return count, nil
}

// FlagOrder sets an order's flag, except on an order held charge_pending: its
// charge may have gone through, and only reconcile-pending may release it.
func (o *OrdersDB) FlagOrder(ctx context.Context, id int, flag string) error {
	_, err := o.pool.Exec(ctx, `UPDATE orders SET "Flag" = $2 WHERE id = $1 AND "Flag" IS DISTINCT FROM $3`,
		id, flag, common.OrderFlagChargePending)
	return err
}

// GetFlaggedOrders returns all orders with Flag='torenew'
// Returns a slice of orders with id, Flag, and AccountID
func (o *OrdersDB) GetFlaggedOrders(ctx context.Context) ([]Order, error) {
	query := `
		SELECT id, "Flag", "AccountID", "Status"
		FROM orders
		WHERE "Flag" = $1
	`

	rows, err := o.pool.Query(ctx, query, common.OrderFlagToRenew)
	if err != nil {
		return nil, fmt.Errorf("o.pool.Query: %w", err)
	}
	defer rows.Close()

	var orders []Order
	for rows.Next() {
		var order Order
		if err := rows.Scan(&order.ID, &order.Flag, &order.AccountID, &order.Status); err != nil {
			return nil, fmt.Errorf("rows.Scan: %w", err)
		}
		orders = append(orders, order)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows.Err: %w", err)
	}

	return orders, nil
}

func (o *OrdersDB) GetOrderIDsToRenew(ctx context.Context) ([]uint, error) {
	sqlQuery := `
	SELECT id FROM orders 
	WHERE ("Status" = $1 OR "Status" = $2)
	AND "Type" = 'recurring'
	AND "Flag" = $3
	`

	rows, err := o.pool.Query(ctx, sqlQuery, common.OrderStatusPaid, common.OrderStatusNoSuccess, common.OrderFlagToRenew)
	if err != nil {
		return nil, fmt.Errorf("o.pool.Query: %w", err)
	}
	defer rows.Close()

	var orderIDs []uint
	for rows.Next() {
		var id uint
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("rows.Scan: %w", err)
		}
		orderIDs = append(orderIDs, id)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows.Err: %w", err)
	}

	return orderIDs, nil
}

// MarkResolvedForRenew transitions orders from pricing_error to torenew.
// Called by retry-pricing-errors after successful re-resolution so that a subsequent
// card decline doesn't leave orders stuck with a stale pricing_error flag.
// Only rows currently flagged pricing_error are updated (guarded against races).
// Processed in batches to keep individual statements cheap on large retry sets.
func (o *OrdersDB) MarkResolvedForRenew(ctx context.Context, orderIDs []uint) error {
	const batchSize = 500
	for i := 0; i < len(orderIDs); i += batchSize {
		end := min(i+batchSize, len(orderIDs))
		batch := orderIDs[i:end]
		_, err := o.pool.Exec(ctx, `
			UPDATE orders SET "Flag" = $1
			WHERE id = ANY($2) AND "Flag" = $3
		`, common.OrderFlagToRenew, batch, common.OrderFlagPricingError)
		if err != nil {
			return fmt.Errorf("o.pool.Exec (batch offset %d): %w", i, err)
		}
	}
	return nil
}

// GetOrderIDsWithPricingError returns IDs of recurring orders flagged as pricing_error.
func (o *OrdersDB) GetOrderIDsWithPricingError(ctx context.Context) ([]uint, error) {
	rows, err := o.pool.Query(ctx, `
		SELECT id FROM orders
		WHERE "Type" = 'recurring'
		AND "Flag" = $1
		AND "Status" IN ($2, $3)
	`, common.OrderFlagPricingError, common.OrderStatusPaid, common.OrderStatusNoSuccess)
	if err != nil {
		return nil, fmt.Errorf("o.pool.Query: %w", err)
	}
	defer rows.Close()

	var orderIDs []uint
	for rows.Next() {
		var id uint
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("rows.Scan: %w", err)
		}
		orderIDs = append(orderIDs, id)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows.Err: %w", err)
	}

	return orderIDs, nil
}

// ClearAllFlags clears the billing flags of every order but those held
// charge_pending. A held charge may have gone through: clearing it would let
// FlagOrdersToRenew pick the order and charge it again, and reconcile-pending,
// which looks only at held orders, would never settle its payment. A hold
// outlives billing runs, months included, until reconcile-pending settles it.
func (o *OrdersDB) ClearAllFlags(ctx context.Context) error {
	_, err := o.pool.Exec(ctx, `UPDATE orders SET "Flag" = '' WHERE "Flag" IS DISTINCT FROM $1`,
		common.OrderFlagChargePending)
	if err != nil {
		return fmt.Errorf("o.pool.Exec: %w", err)
	}
	// No need to check RowsAffected() as zero rows affected is not an error.
	return nil
}

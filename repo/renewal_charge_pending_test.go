package repo

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
)

// A held order leaves torenew, so a re-run of billing does not pick it up and
// charge it again while its first charge is unsettled.
func TestMarkRenewalChargePending_TakesTheOrderOutOfTorenew(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)

	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(orderID)))

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderFlagChargePending, order.Flag.String)
	toRenew, err := db.GetOrderIDsToRenew(ctx)
	require.NoError(t, err)
	assert.NotContains(t, toRenew, uint(orderID))
}

func TestMarkRenewalChargePending_UnknownOrderIsNoRowsAffected(t *testing.T) {
	db, ctx := newTestDB(t)
	assert.ErrorIs(t, db.MarkRenewalChargePending(ctx, 999999), common.ErrNoRowsAffected)
}

// The held order's pending payment is listed once the cutoff has passed its
// creation, and not before.
func TestGetChargePendingRenewals_ListsHeldPaymentsOlderThanTheCutoff(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)
	data, err := db.LoadRenewalData(ctx, uint(orderID))
	require.NoError(t, err)
	payment, err := db.CreateRenewalPayment(ctx, data, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(orderID)))

	pending, err := db.GetChargePendingRenewals(ctx, time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, []PendingCharge{{OrderID: uint(orderID), PaymentID: payment.ID}}, pending)

	tooEarly, err := db.GetChargePendingRenewals(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Empty(t, tooEarly)
}

// Only held orders, and of each only its newest pending payment: an older
// pending payment left by an earlier run is not the charge in question.
func TestGetChargePendingRenewals_OnlyHeldOrdersAndTheirNewestPendingPayment(t *testing.T) {
	db, ctx := newTestDB(t)
	accountID, heldID, _ := setupRenewalTestData(t, db, ctx)
	heldData, err := db.LoadRenewalData(ctx, uint(heldID))
	require.NoError(t, err)
	_, err = db.CreateRenewalPayment(ctx, heldData, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	newest, err := db.CreateRenewalPayment(ctx, heldData, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(heldID)))

	// A torenew order with a pending payment (a run in progress) is not held.
	otherID := addRenewalOrder(t, db, ctx, accountID)
	otherData, err := db.LoadRenewalData(ctx, uint(otherID))
	require.NoError(t, err)
	_, err = db.CreateRenewalPayment(ctx, otherData, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)

	pending, err := db.GetChargePendingRenewals(ctx, time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, []PendingCharge{{OrderID: uint(heldID), PaymentID: newest.ID}}, pending)
}

// Settled as not charged, a held order goes back to torenew for the next run.
func TestFinalizeRenewal_DeclineReturnsAHeldOrderToTorenew(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)
	data, err := db.LoadRenewalData(ctx, uint(orderID))
	require.NoError(t, err)
	payment, err := db.CreateRenewalPayment(ctx, data, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(orderID)))

	payment.PaymentStatus = null.StringFrom(common.PaymentStatusFailed)
	payment.Success = null.StringFrom("0")
	require.NoError(t, db.FinalizeRenewal(ctx, uint(orderID), payment))

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderFlagToRenew, order.Flag.String)
	assert.Equal(t, common.OrderStatusNoSuccess, order.Status.String)
	pending, err := db.GetChargePendingRenewals(ctx, time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.Empty(t, pending, "a settled payment is no longer pending")
}

// A course registration's first charge held and then settled as not charged:
// the payment fails, the order stays scheduled for the next day's retry, and
// the hold is released (flag cleared, not torenew, which is the monthly run's).
// Left charge_pending, reconcile-pending reported it as stranded every night.
func TestFinalizeRenewal_DeclineReleasesAHeldScheduledOrder(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-held-student", time.Now().Add(-time.Hour), true)
	payment := heldRenewalPayment(t, db, ctx, orderID)

	payment.PaymentStatus = null.StringFrom(common.PaymentStatusFailed)
	payment.Success = null.StringFrom("0")
	require.NoError(t, db.FinalizeRenewal(ctx, uint(orderID), payment))

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderStatusScheduled, order.Status.String, "a decline leaves a registration scheduled")
	assert.False(t, order.Flag.Valid, "the hold is released, and not to torenew")
	stranded, err := db.GetStrandedChargePendingOrders(ctx)
	require.NoError(t, err)
	assert.Empty(t, stranded)
	due, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Contains(t, due, uint(orderID), "retried by the next charge-scheduled")
}

// A membership cancelled while its charge was held keeps its cancel when the
// charge settles as not charged, and is not left held either.
func TestFinalizeRenewal_DeclineReleasesAHeldCancelledOrder(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)
	payment := heldRenewalPayment(t, db, ctx, orderID)
	_, err := db.pool.Exec(ctx, `UPDATE orders SET "Status" = $1 WHERE id = $2`, common.OrderStatusCancelled, orderID)
	require.NoError(t, err)

	payment.PaymentStatus = null.StringFrom(common.PaymentStatusFailed)
	payment.Success = null.StringFrom("0")
	require.NoError(t, db.FinalizeRenewal(ctx, uint(orderID), payment))

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderStatusCancelled, order.Status.String)
	assert.False(t, order.Flag.Valid, "a cancelled membership is not put back to torenew")
	stranded, err := db.GetStrandedChargePendingOrders(ctx)
	require.NoError(t, err)
	assert.Empty(t, stranded)
}

// heldRenewalPayment creates the order's renewal payment and holds the order
// charge_pending, as processOrder does on a charge with no known outcome.
func heldRenewalPayment(t *testing.T, db *OrdersDB, ctx context.Context, orderID int) *Payment {
	t.Helper()
	data, err := db.LoadRenewalData(ctx, uint(orderID))
	require.NoError(t, err)
	payment, err := db.CreateRenewalPayment(ctx, data, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(orderID)))
	return payment
}

// Settled as charged, a held order is renewed like any successful charge.
func TestFinalizeRenewal_SuccessRenewsAHeldOrder(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)
	data, err := db.LoadRenewalData(ctx, uint(orderID))
	require.NoError(t, err)
	payment, err := db.CreateRenewalPayment(ctx, data, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(orderID)))

	payment.PaymentStatus = null.StringFrom(common.PaymentStatusSuccess)
	payment.Success = null.StringFrom("1")
	require.NoError(t, db.FinalizeRenewal(ctx, uint(orderID), payment))

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderFlagRenewed, order.Flag.String)
	assert.Equal(t, common.OrderStatusPaid, order.Status.String)
}

// The torenew reset applies to held orders only: a decline on an order with any
// other flag leaves the flag as it was.
func TestFinalizeRenewal_DeclineLeavesOtherFlagsAlone(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)
	data, err := db.LoadRenewalData(ctx, uint(orderID))
	require.NoError(t, err)
	payment, err := db.CreateRenewalPayment(ctx, data, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	require.NoError(t, db.FlagOrder(ctx, orderID, common.OrderFlagSkip))

	payment.PaymentStatus = null.StringFrom(common.PaymentStatusFailed)
	payment.Success = null.StringFrom("0")
	require.NoError(t, db.FinalizeRenewal(ctx, uint(orderID), payment))

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderFlagSkip, order.Flag.String)
}

// The flag step of billing start must not release a hold. ClearAllFlags
// keeps it, and FlagOrdersToRenew, which picks the order (paid, globalmembership,
// last paid before this month), leaves it held instead of setting torenew.
// Otherwise the order is charged again and its payment never settled.
func TestFlagStep_KeepsAHeldOrderHeld(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)
	_, err := db.pool.Exec(ctx, `UPDATE orders SET userkey = 'uk-held', "ProductType" = $1,
		"Status" = $2, "PaymentDate" = now() - interval '2 months' WHERE id = $3`,
		common.ProductTypeGlobalMembership, common.OrderStatusPaid, orderID)
	require.NoError(t, err)
	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(orderID)))

	require.NoError(t, db.ClearAllFlags(ctx))
	now := time.Now()
	_, err = db.FlagOrdersToRenew(ctx, int64(now.Month()), int64(now.Year()))
	require.NoError(t, err)

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderFlagChargePending, order.Flag.String)
	toRenew, err := db.GetOrderIDsToRenew(ctx)
	require.NoError(t, err)
	assert.NotContains(t, toRenew, uint(orderID))
}

// A payment is finalized once. A second run settling it again (overlapping
// reconcile-pending runs) is refused, and the first outcome stands: here a
// renewed order must not be turned back to nosuccess.
func TestFinalizeRenewal_RefusesAPaymentNoLongerPending(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)
	data, err := db.LoadRenewalData(ctx, uint(orderID))
	require.NoError(t, err)
	payment, err := db.CreateRenewalPayment(ctx, data, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)

	charged := *payment
	charged.PaymentStatus = null.StringFrom(common.PaymentStatusSuccess)
	charged.Success = null.StringFrom("1")
	require.NoError(t, db.FinalizeRenewal(ctx, uint(orderID), &charged))

	declined := *payment
	declined.PaymentStatus = null.StringFrom(common.PaymentStatusFailed)
	declined.Success = null.StringFrom("0")
	err = db.FinalizeRenewal(ctx, uint(orderID), &declined)
	require.ErrorIs(t, err, common.ErrPaymentNotPending)
	assert.ErrorIs(t, err, common.ErrPostPayment)

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderStatusPaid, order.Status.String)
	assert.Equal(t, common.OrderFlagRenewed, order.Flag.String)
	stored, err := db.GetPaymentByID(ctx, payment.ID)
	require.NoError(t, err)
	assert.Equal(t, common.PaymentStatusSuccess, stored.PaymentStatus.String)
}

// A charge settled later is dated when it was made: settled in the next month,
// PaymentDate must still fall in the month charged, or FlagOrdersToRenew takes
// the member as paid for the next month too.
func TestFinalizeRenewal_PaymentDateIsWhenTheChargeWasMade(t *testing.T) {
	db, ctx := newTestDB(t)
	_, orderID, _ := setupRenewalTestData(t, db, ctx)
	data, err := db.LoadRenewalData(ctx, uint(orderID))
	require.NoError(t, err)
	payment, err := db.CreateRenewalPayment(ctx, data, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	chargedAt := time.Now().Add(-40 * 24 * time.Hour).Truncate(time.Second)
	_, err = db.pool.Exec(ctx, `UPDATE payments SET created_at = $1 WHERE id = $2`, chargedAt, payment.ID)
	require.NoError(t, err)

	payment.PaymentStatus = null.StringFrom(common.PaymentStatusSuccess)
	payment.Success = null.StringFrom("1")
	require.NoError(t, db.FinalizeRenewal(ctx, uint(orderID), payment))

	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	assert.WithinDuration(t, chargedAt, order.PaymentDate.Time, time.Second)
}

// addRenewalOrder adds a second torenew recurring order with a successful
// payment to an existing account (one account per key, so setupRenewalTestData
// cannot run twice in a test).
func addRenewalOrder(t *testing.T, db *OrdersDB, ctx context.Context, accountID int) int {
	t.Helper()
	var orderID int
	createStr, numStr, args := prepareOrderCreateQuery(Order{
		AccountID: null.IntFrom(accountID), Amount: null.Float64From(80),
		Currency: null.StringFrom(common.CurrencyNIS), Type: null.StringFrom("recurring"),
		Status: null.StringFrom(common.OrderStatusPaid), Flag: null.StringFrom(common.OrderFlagToRenew),
	})
	require.NoError(t, db.pool.QueryRow(ctx,
		fmt.Sprintf(`INSERT INTO orders (%s) VALUES (%s) RETURNING id`, createStr, numStr), args...).Scan(&orderID))
	createPStr, numPStr, pArgs := preparePaymentCreateQuery(Payment{
		OrderID: null.IntFrom(orderID), Amount: null.Float64From(80), Currency: null.StringFrom(common.CurrencyNIS),
		PelecardToken: null.StringFrom("TOKEN_DEF"), AuthNo: null.StringFrom("AUTH_456"),
		PaymentStatus: null.StringFrom(common.PaymentStatusSuccess), Success: null.StringFrom("1"),
	})
	var paymentID int
	require.NoError(t, db.pool.QueryRow(ctx,
		fmt.Sprintf(`INSERT INTO payments (%s) VALUES (%s) RETURNING id`, createPStr, numPStr), pArgs...).Scan(&paymentID))
	return orderID
}

// A held order whose pending payment was settled by hand is stranded; one still
// holding a pending payment is GetChargePendingRenewals' and is not listed.
func TestGetStrandedChargePendingOrders_ListsHeldOrdersWithNoPendingPayment(t *testing.T) {
	db, pool, ctx := newTestDBWithPool(t)
	accountID, strandedID, _ := setupRenewalTestData(t, db, ctx)
	strandedData, err := db.LoadRenewalData(ctx, uint(strandedID))
	require.NoError(t, err)
	settled, err := db.CreateRenewalPayment(ctx, strandedData, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(strandedID)))
	_, err = pool.Exec(ctx, `UPDATE payments SET "PaymentStatus"=$1 WHERE id=$2`, common.PaymentStatusSuccess, settled.ID)
	require.NoError(t, err)

	heldID := addRenewalOrder(t, db, ctx, accountID)
	heldData, err := db.LoadRenewalData(ctx, uint(heldID))
	require.NoError(t, err)
	_, err = db.CreateRenewalPayment(ctx, heldData, 80, common.CurrencyNIS, "v1", null.JSON{}, "t")
	require.NoError(t, err)
	require.NoError(t, db.MarkRenewalChargePending(ctx, uint(heldID)))

	stranded, err := db.GetStrandedChargePendingOrders(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(strandedID)}, stranded)
}

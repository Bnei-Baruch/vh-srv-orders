package repo

import (
	"context"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
)

// nextMonthTenth is a charge day safely in the future: the 10th of next month, UTC midnight.
func nextMonthTenth() time.Time {
	n := time.Now().UTC()
	return time.Date(n.Year(), n.Month()+1, 10, 0, 0, 0, 0, time.UTC)
}

// chargeOnCoupon is a pay-at-course-end coupon: 3 benefit months from the charge month.
func chargeOnCoupon(code string) Coupon {
	c := percentCoupon(code, 3, 10)
	c.ChargeOn = null.TimeFrom(nextMonthTenth())
	c.RedeemUntil = c.ChargeOn.Time
	return c
}

func scheduledReq(kc string) RequestOrder {
	return RequestOrder{
		UserKey:       null.StringFrom(kc),
		Email:         null.StringFrom(kc + "@example.com"),
		FirstName:     null.StringFrom("Test"),
		LastName:      null.StringFrom("Student"),
		Currency:      null.StringFrom(common.CurrencyNIS),
		Organization:  null.StringFrom("ben2"),
		OrderLanguage: null.StringFrom(common.OrderLanguageEnglish),
	}
}

func accountForKey(t *testing.T, db *OrdersDB, ctx context.Context, kc string) int {
	t.Helper()
	id, err := db.CreateAccount(ctx, Account{Email: null.StringFrom(kc + "@example.com"), UserKey: null.StringFrom(kc)})
	require.NoError(t, err)
	return id
}

func activeCard(t *testing.T, db *OrdersDB, ctx context.Context, accountID int) int {
	t.Helper()
	id, err := db.CreateCardDetailsAndGetId(ctx, CardDetails{
		AccountID: null.IntFrom(accountID), Token: null.StringFrom("CARD-TOKEN"), CCNumber: null.StringFrom("1234"),
		CCExpDate: null.StringFrom("1230"), Active: null.BoolFrom(true),
	})
	require.NoError(t, err)
	return id
}

// scheduledOrder inserts a scheduled order directly, on its own account.
func scheduledOrder(t *testing.T, db *OrdersDB, ctx context.Context, kc string, chargeOn time.Time, withCard bool) int {
	t.Helper()
	accountID := accountForKey(t, db, ctx, kc)
	o := Order{
		AccountID: null.IntFrom(accountID), Status: null.StringFrom(common.OrderStatusScheduled),
		Type: null.StringFrom(common.OrderTypeRecurring), ProductType: null.StringFrom(common.ProductTypeGlobalMembership),
		Currency: null.StringFrom(common.CurrencyNIS), StartingDate: null.TimeFrom(chargeOn),
		Amount: null.Float64From(0),
	}
	if withCard {
		o.CardDetailsId = null.IntFrom(activeCard(t, db, ctx, accountID))
	}
	courseRedemption(t, db, ctx, kc, chargeOn)
	return insertOrder(t, db, ctx, o, kc)
}

// courseRedemption gives kc a redemption of a coupon charging on chargeOn.
func courseRedemption(t *testing.T, db *OrdersDB, ctx context.Context, kc string, chargeOn time.Time) {
	t.Helper()
	c := chargeOnCoupon("COURSE-" + kc + chargeOn.Format("-060102"))
	c.ChargeOn = null.TimeFrom(chargeOn)
	c.RedeemUntil = chargeOn
	c.RedeemFrom = chargeOn.Add(-time.Hour)
	insertRedemption(t, db, ctx, mustCreate(t, db, ctx, c).ID, kc, 0, 90, false)
}

func TestRedeemCoupon_ChargeOn_WindowStartsInChargeMonth(t *testing.T) {
	db, ctx := newTestDB(t)
	c := mustCreate(t, db, ctx, chargeOnCoupon("COURSE-AAAAA"))

	r, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-AAAAA", "IL")
	require.NoError(t, err)

	chargeOn := c.ChargeOn.Time.UTC()
	assert.True(t, r.ChargeOn.Valid)
	assert.True(t, chargeOn.Equal(r.ChargeOn.Time))
	assert.Equal(t, time.Date(chargeOn.Year(), chargeOn.Month(), 1, 0, 0, 0, 0, time.UTC), r.BenefitStart.UTC())
	assert.Equal(t, time.Date(chargeOn.Year(), chargeOn.Month()+3, 1, 0, 0, 0, 0, time.UTC), r.BenefitEnd.UTC())
}

// A retry after a failed registration still gets the charge day once the
// coupon is full (its own redemption counts) or its redeem window closed.
func TestRedeemCoupon_ChargeOn_RetryWhenFullOrClosed(t *testing.T) {
	db, ctx := newTestDB(t)
	c := chargeOnCoupon("COURSE-FULLX")
	c.MaxRedemptions = 1
	chargeOn := mustCreate(t, db, ctx, c).ChargeOn.Time
	_, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-FULLX", "IL")
	require.NoError(t, err)

	r, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-FULLX", "IL")
	assert.ErrorIs(t, err, common.ErrCouponAlreadyRedeemed, "full")
	assert.True(t, chargeOn.Equal(r.ChargeOn.Time))

	_, err = db.pool.Exec(ctx, `UPDATE coupons SET redeem_until = now() - interval '1 hour' WHERE code = $1`, c.Code)
	require.NoError(t, err)
	r, err = db.RedeemCoupon(ctx, "kc-student", "COURSE-FULLX", "IL")
	assert.ErrorIs(t, err, common.ErrCouponAlreadyRedeemed, "closed")
	assert.True(t, chargeOn.Equal(r.ChargeOn.Time))
}

// Entered again after a revoke or after the charge day, the code no longer sends
// the page back to registering: the 409 carries no charge day.
func TestRedeemCoupon_ChargeOn_AgainAfterRevokeOrChargeDay_NoChargeDay(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, chargeOnCoupon("COURSE-AGAIN"))
	for _, kc := range []string{"kc-revoked", "kc-late"} {
		_, err := db.RedeemCoupon(ctx, kc, "COURSE-AGAIN", "IL")
		require.NoError(t, err)
	}
	_, err := db.pool.Exec(ctx, `UPDATE coupon_redemptions SET revoked_at = now() WHERE keycloak_id = 'kc-revoked'`)
	require.NoError(t, err)

	r, err := db.RedeemCoupon(ctx, "kc-revoked", "COURSE-AGAIN", "IL")
	assert.ErrorIs(t, err, common.ErrCouponAlreadyRedeemed)
	assert.False(t, r.ChargeOn.Valid, "revoked")

	_, err = db.pool.Exec(ctx, `UPDATE coupons SET charge_on = now() - interval '1 hour' WHERE code = 'COURSE-AGAIN'`)
	require.NoError(t, err)
	r, err = db.RedeemCoupon(ctx, "kc-late", "COURSE-AGAIN", "IL")
	assert.ErrorIs(t, err, common.ErrCouponAlreadyRedeemed)
	assert.False(t, r.ChargeOn.Valid, "after the charge day")

	_, err = db.pool.Exec(ctx, `UPDATE coupons SET charge_on = now() + interval '1 day', enabled = false WHERE code = 'COURSE-AGAIN'`)
	require.NoError(t, err)
	r, err = db.RedeemCoupon(ctx, "kc-late", "COURSE-AGAIN", "IL")
	assert.ErrorIs(t, err, common.ErrCouponAlreadyRedeemed)
	assert.False(t, r.ChargeOn.Valid, "coupon disabled")
}

func TestRedeemCoupon_ChargeOn_MemberGetsItOnTheirOrder(t *testing.T) {
	db, ctx := newTestDB(t)
	c := mustCreate(t, db, ctx, chargeOnCoupon("COURSE-BBBBB"))
	accountID := accountForKey(t, db, ctx, "kc-member")
	insertOrder(t, db, ctx, renewableOrder(accountID, common.OrderStatusNoSuccess, time.Now().AddDate(0, -1, 0)), "kc-member")

	r, err := db.RedeemCoupon(ctx, "kc-member", "COURSE-BBBBB", "IL")
	require.NoError(t, err)
	chargeOn := c.ChargeOn.Time.UTC()
	assert.Equal(t, time.Date(chargeOn.Year(), chargeOn.Month(), 1, 0, 0, 0, 0, time.UTC), r.BenefitStart.UTC(),
		"the coupon prices their monthly charges from the course-end month")

	_, err = db.CreateScheduledOrder(ctx, scheduledReq("kc-member"))
	assert.ErrorIs(t, err, common.ErrCouponActiveMember, "no second order next to the one the monthly run charges")
}

func TestRedeemCoupon_PlainCoupon_StillOpenToMembers(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, percentCoupon("PLAIN-AAAAA", 3, 10))
	accountID := accountForKey(t, db, ctx, "kc-member")
	insertOrder(t, db, ctx, renewableOrder(accountID, common.OrderStatusPaid, time.Now()), "kc-member")

	r, err := db.RedeemCoupon(ctx, "kc-member", "PLAIN-AAAAA", "IL")
	require.NoError(t, err)
	assert.False(t, r.ChargeOn.Valid)
}

func TestCreateScheduledOrder_OrderWaitsForChargeDay(t *testing.T) {
	db, ctx := newTestDB(t)
	c := mustCreate(t, db, ctx, chargeOnCoupon("COURSE-CCCCC"))
	_, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-CCCCC", "IL")
	require.NoError(t, err)

	order, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	require.NoError(t, err)
	assert.Equal(t, common.OrderStatusScheduled, order.Status.String)
	assert.Equal(t, common.OrderTypeRecurring, order.Type.String)
	assert.Equal(t, common.ProductTypeGlobalMembership, order.ProductType.String)
	assert.True(t, c.ChargeOn.Time.Equal(order.StartingDate.Time))
	assert.False(t, order.PaymentDate.Valid)

	again, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	require.NoError(t, err)
	assert.Equal(t, order.ID, again.ID, "a repeated call returns the open order, never a second one")
}

func TestCreateScheduledOrder_WithoutChargeOnRedemption(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, percentCoupon("PLAIN-BBBBB", 3, 10))
	_, err := db.RedeemCoupon(ctx, "kc-student", "PLAIN-BBBBB", "IL")
	require.NoError(t, err)

	_, err = db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	assert.ErrorIs(t, err, common.ErrNoScheduledCoupon)
}

func TestCreateScheduledOrder_RefusesRecurringMember(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, chargeOnCoupon("COURSE-DDDDD"))
	_, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-DDDDD", "IL")
	require.NoError(t, err)
	accountID := accountForKey(t, db, ctx, "kc-student")
	insertOrder(t, db, ctx, renewableOrder(accountID, common.OrderStatusPaid, time.Now()), "kc-student")

	_, err = db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	assert.ErrorIs(t, err, common.ErrCouponActiveMember)
}

// A former member, whose old order has been declining for a year, signs up like a new one.
func TestCreateScheduledOrder_FormerMemberSignsUp(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, chargeOnCoupon("COURSE-FFFFF"))
	_, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-FFFFF", "IL")
	require.NoError(t, err)
	accountID := accountForKey(t, db, ctx, "kc-student")
	insertOrder(t, db, ctx, renewableOrder(accountID, common.OrderStatusNoSuccess, time.Now().AddDate(-1, 0, 0)), "kc-student")

	_, err = db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	assert.NoError(t, err)
}

func TestScheduledOrder_InvisibleToMonthlyRunAndMembership(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-student", nextMonthTenth(), true)
	now := time.Now()

	_, err := db.FlagOrdersToRenew(ctx, int64(now.Month()), int64(now.Year()))
	require.NoError(t, err)
	assert.Empty(t, getOrderFlag(t, db, ctx, orderID), "the monthly run must not flag a scheduled order")
	ids, err := db.GetOrderIDsToRenew(ctx)
	require.NoError(t, err)
	assert.NotContains(t, ids, uint(orderID))

	member, err := db.HasPaidMembership(ctx, "kc-student@example.com")
	require.NoError(t, err)
	assert.False(t, member, "a scheduled order gives no access")
}

func TestGetScheduledOrderIDsDue_DueWithCardOnly(t *testing.T) {
	db, ctx := newTestDB(t)
	due := scheduledOrder(t, db, ctx, "kc-due", time.Now().Add(-time.Hour), true)
	scheduledOrder(t, db, ctx, "kc-no-card", time.Now().Add(-time.Hour), false)
	scheduledOrder(t, db, ctx, "kc-future", nextMonthTenth(), true)
	cancelled := scheduledOrder(t, db, ctx, "kc-cancelled", time.Now().Add(-time.Hour), true)
	_, err := db.pool.Exec(ctx, `UPDATE orders SET "Status" = $1 WHERE id = $2`, common.OrderStatusScheduledCancelled, cancelled)
	require.NoError(t, err)

	ids, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(due)}, ids)
}

func TestCancelScheduledOrder_WithdrawsOrderAndCard_MayRegisterAgain(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, chargeOnCoupon("COURSE-EEEEE"))
	_, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-EEEEE", "IL")
	require.NoError(t, err)
	order, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	require.NoError(t, err)
	cardID := activeCard(t, db, ctx, order.AccountID.Int)
	require.NoError(t, db.PatchOrderByID(ctx, Order{CardDetailsId: null.IntFrom(cardID)}, order.ID))

	require.NoError(t, db.CancelScheduledOrder(ctx, order.ID, ""))

	got, err := db.GetOrderByID(ctx, uint(order.ID))
	require.NoError(t, err)
	assert.Equal(t, common.OrderStatusScheduledCancelled, got.Status.String)
	card, err := db.GetCardDetailById(ctx, cardID)
	require.NoError(t, err)
	assert.False(t, card.Active.Bool, "the saved card is switched off")

	assert.ErrorIs(t, db.CancelScheduledOrder(ctx, order.ID, ""), common.ErrNoRowsAffected, "only once")
	again, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	require.NoError(t, err, "the redemption stays, so a change of mind needs no support")
	assert.NotEqual(t, order.ID, again.ID)
}

func TestCancelScheduledOrder_LeavesOtherOrdersAlone(t *testing.T) {
	db, ctx := newTestDB(t)
	accountID := accountForKey(t, db, ctx, "kc-member")
	paid := insertOrder(t, db, ctx, renewableOrder(accountID, common.OrderStatusPaid, time.Now()), "kc-member")

	assert.ErrorIs(t, db.CancelScheduledOrder(ctx, paid, ""), common.ErrNoRowsAffected)
	got, err := db.GetOrderByID(ctx, uint(paid))
	require.NoError(t, err)
	assert.Equal(t, common.OrderStatusPaid, got.Status.String)
}

func TestLoadRenewalData_FirstChargeTakesTheSavedCard(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-due", time.Now().Add(-time.Hour), true)

	data, err := db.LoadRenewalData(ctx, uint(orderID))
	require.NoError(t, err)
	require.NotNil(t, data.Card)
	assert.Equal(t, "CARD-TOKEN", data.Card.Token.String)
	assert.False(t, data.PrevPayment.PelecardToken.Valid, "no earlier payment to copy from")
}

func TestLoadRenewalData_NoPaymentAndNoCard_StillFails(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-no-card", time.Now().Add(-time.Hour), false)

	_, err := db.LoadRenewalData(ctx, uint(orderID))
	assert.ErrorIs(t, err, common.ErrPrePayment)
}

func TestLoadRenewalData_CardWithoutPaidPayment_NotPayAtCourseEnd_StillFails(t *testing.T) {
	db, ctx := newTestDB(t)
	accountID := accountForKey(t, db, ctx, "kc-declined")
	o := renewableOrder(accountID, common.OrderStatusNoSuccess, time.Now())
	o.CardDetailsId = null.IntFrom(activeCard(t, db, ctx, accountID))
	orderID := insertOrder(t, db, ctx, o, "kc-declined")

	_, err := db.LoadRenewalData(ctx, uint(orderID))
	assert.ErrorIs(t, err, common.ErrPrePayment, "a declined checkout with a card added later is not charged")
}

func TestGetOrderIDsWithPricingError_LeavesScheduledToChargeScheduled(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-due", time.Now().Add(-time.Hour), true)
	require.NoError(t, db.FlagOrder(ctx, orderID, common.OrderFlagPricingError))

	ids, err := db.GetOrderIDsWithPricingError(ctx)
	require.NoError(t, err)
	assert.NotContains(t, ids, uint(orderID))
}

func TestCloseStaleScheduledOrders_MemberMeanwhileOrRevokedCoupon(t *testing.T) {
	db, ctx := newTestDB(t)
	dueAt := time.Now().Add(-time.Hour)
	member := scheduledOrder(t, db, ctx, "kc-member", dueAt, true)
	order, err := db.GetOrderByID(ctx, uint(member))
	require.NoError(t, err)
	insertOrder(t, db, ctx, renewableOrder(order.AccountID.Int, common.OrderStatusPaid, time.Now()), "kc-member")
	revoked := scheduledOrder(t, db, ctx, "kc-revoked", dueAt, true)
	_, err = db.pool.Exec(ctx, `UPDATE coupon_redemptions SET revoked_at = now() WHERE keycloak_id = 'kc-revoked'`)
	require.NoError(t, err)
	fine := scheduledOrder(t, db, ctx, "kc-fine", dueAt, true)
	scheduledOrder(t, db, ctx, "kc-future", nextMonthTenth(), true)

	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uint{uint(member), uint(revoked)}, closed)
	got, err := db.GetOrderByID(ctx, uint(member))
	require.NoError(t, err)
	assert.Equal(t, common.OrderStatusScheduledCancelled, got.Status.String, "closed, not merely skipped")
	due, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(fine)}, due)
}

func TestCloseStaleScheduledOrders_NoCardOrDecliningTooLong(t *testing.T) {
	db, ctx := newTestDB(t)
	noCard := scheduledOrder(t, db, ctx, "kc-nocard", time.Now().Add(-time.Hour), false)
	declining := scheduledOrder(t, db, ctx, "kc-declining", time.Now().AddDate(0, 0, -common.ScheduledRetryDays-1), true)
	retrying := scheduledOrder(t, db, ctx, "kc-retrying", time.Now().AddDate(0, 0, -3), true)

	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uint{uint(noCard), uint(declining)}, closed)
	got, err := db.GetOrderByID(ctx, uint(declining))
	require.NoError(t, err)
	card, err := db.GetCardDetailById(ctx, got.CardDetailsId.Int)
	require.NoError(t, err)
	assert.False(t, card.Active.Bool, "the closed registration's card is switched off")
	due, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(retrying)}, due, "a decline 3 days ago is still retried")
}

func TestCreateScheduledOrder_LeftoverOrderMovesToNewChargeDay(t *testing.T) {
	db, ctx := newTestDB(t)
	leftover := scheduledOrder(t, db, ctx, "kc-student", nextMonthTenth().AddDate(0, 2, 0), true) // course A, later
	c := mustCreate(t, db, ctx, chargeOnCoupon("COURSE-BBBBB"))
	_, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-BBBBB", "IL")
	require.NoError(t, err)

	order, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	require.NoError(t, err)
	assert.Equal(t, leftover, order.ID)
	assert.True(t, c.ChargeOn.Time.Equal(order.StartingDate.Time), "charged on course B's day, not A's")
	assert.False(t, order.CardDetailsId.Valid, "the card was checked against A's day; the page saves one again")
}

func TestCreateScheduledOrder_DueOrderStaysAsItIs(t *testing.T) {
	db, ctx := newTestDB(t)
	due := time.Now().Add(-time.Hour)
	dueID := scheduledOrder(t, db, ctx, "kc-student", due, true) // course A, being retried
	mustCreate(t, db, ctx, chargeOnCoupon("COURSE-GGGGG"))
	_, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-GGGGG", "IL")
	require.NoError(t, err)

	order, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	require.NoError(t, err)
	assert.Equal(t, dueID, order.ID)
	assert.True(t, due.Truncate(time.Microsecond).Equal(order.StartingDate.Time), "a charge may be running on it")
	assert.True(t, order.CardDetailsId.Valid, "its card stays")
}

// A cancel stops the retries of a declined first charge, but not a charge that may have gone through.
func TestCancelScheduledOrder_InRetryDays(t *testing.T) {
	db, ctx := newTestDB(t)
	unsettled := scheduledOrder(t, db, ctx, "kc-unsettled", time.Now().Add(-time.Hour), true)
	_, err := db.pool.Exec(ctx, `INSERT INTO payments ("OrderID", "PaymentStatus") VALUES ($1, $2)`,
		unsettled, common.PaymentStatusPending)
	require.NoError(t, err)
	declined := scheduledOrder(t, db, ctx, "kc-declined", time.Now().Add(-time.Hour), true)

	assert.ErrorIs(t, db.CancelScheduledOrder(ctx, unsettled, "kc-unsettled"), common.ErrNoRowsAffected)
	assert.NoError(t, db.CancelScheduledOrder(ctx, declined, "kc-declined"))
}

func TestCancelScheduledOrder_OnlyByItsMember(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-student", nextMonthTenth(), true)

	assert.ErrorIs(t, db.CancelScheduledOrder(ctx, orderID, "kc-other"), common.ErrNoRowsAffected)
	assert.NoError(t, db.CancelScheduledOrder(ctx, orderID, "kc-student"))
}

func TestCreateScheduledOrder_RepeatedSameDayKeepsTheCard(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, chargeOnCoupon("COURSE-FFFFF"))
	_, err := db.RedeemCoupon(ctx, "kc-student", "COURSE-FFFFF", "IL")
	require.NoError(t, err)
	order, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-student"))
	require.NoError(t, err)
	cardID := activeCard(t, db, ctx, order.AccountID.Int)
	require.NoError(t, db.PatchOrderByID(ctx, Order{CardDetailsId: null.IntFrom(cardID)}, order.ID))

	again, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-student")) // page reload
	require.NoError(t, err)
	assert.Equal(t, cardID, again.CardDetailsId.Int, "same charge day: the saved card stays")
}

// A decline never overwrites a cancel (by the member, or by staff).
func TestFinalizeRenewal_DeclineLeavesCancelledOrder(t *testing.T) {
	for _, status := range []string{common.OrderStatusScheduledCancelled, common.OrderStatusCancelled} {
		t.Run(status, func(t *testing.T) {
			db, ctx := newTestDB(t)
			orderID := scheduledOrder(t, db, ctx, "kc-due", time.Now().Add(-time.Hour), true)
			data, err := db.LoadRenewalData(ctx, uint(orderID))
			require.NoError(t, err)
			payment, err := db.CreateRenewalPayment(ctx, data, 10, common.CurrencyNIS, "v2", null.JSON{}, "")
			require.NoError(t, err)
			_, err = db.pool.Exec(ctx, `UPDATE orders SET "Status" = $1 WHERE id = $2`, status, orderID)
			require.NoError(t, err) // cancelled while the charge ran

			payment.Success = null.StringFrom("0")
			payment.PaymentStatus = null.StringFrom(common.PaymentStatusFailed)
			require.NoError(t, db.FinalizeRenewal(ctx, uint(orderID), payment))
			got, err := db.GetOrderByID(ctx, uint(orderID))
			require.NoError(t, err)
			assert.Equal(t, status, got.Status.String, "not turned into a nosuccess membership")
			member, err := db.HasPaidMembership(ctx, "kc-due@example.com")
			require.NoError(t, err)
			assert.False(t, member)
		})
	}
}

func TestGetScheduledOrderIDsDue_NotAfterAnUnsettledCharge(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-due", time.Now().AddDate(0, 0, -common.ScheduledRetryDays-1), true)
	_, err := db.pool.Exec(ctx, `INSERT INTO payments ("OrderID", "PaymentStatus") VALUES ($1, $2)`,
		orderID, common.PaymentStatusPending)
	require.NoError(t, err)

	due, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Empty(t, due, "the card may have been charged already: not charged again")
	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.Empty(t, closed, "nor closed, so its card stays for whoever settles it")
	blocked, err := db.GetBlockedScheduledOrderIDs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(orderID)}, blocked, "reported daily for staff to settle")
}

func TestCloseStaleScheduledOrders_CouponNoLongerPrices(t *testing.T) {
	db, ctx := newTestDB(t)
	dueAt := time.Now().Add(-time.Hour)
	disabled := scheduledOrder(t, db, ctx, "kc-disabled", dueAt, true)
	_, err := db.pool.Exec(ctx, `UPDATE coupons SET enabled = false WHERE code LIKE 'COURSE-kc-disabled%'`)
	require.NoError(t, err)
	ended := scheduledOrder(t, db, ctx, "kc-ended", dueAt, true)
	_, err = db.pool.Exec(ctx, `UPDATE coupon_redemptions SET benefit_end = now() - interval '2 hours' WHERE keycloak_id = 'kc-ended'`) // before the charge day
	require.NoError(t, err)

	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uint{uint(disabled), uint(ended)}, closed, "closed rather than charged at full price")
}

// An old order whose account lost its UserKey (migration 28 made empty ones NULL) is
// still the member's through orders.userkey.
func TestGetAllOrders_KeycloakID_MatchesOrderUserKey(t *testing.T) {
	db, ctx := newTestDB(t)
	var acc int
	require.NoError(t, db.pool.QueryRow(ctx, `INSERT INTO accounts ("Email") VALUES ('old@test.test') RETURNING id`).Scan(&acc))
	_, err := db.pool.Exec(ctx, `INSERT INTO orders ("AccountID", userkey, "Status", "Amount", "Type", "ProductType", updated_at)
		VALUES ($1, 'kc-old', 'paid', 0, 'recurring', 'globalmembership', now() - interval '1 second')`, acc)
	require.NoError(t, err)

	to := time.Now().Add(time.Hour)
	orders, err := db.GetAllOrders(ctx, 0, 10, nil, &to, "", "", "", "", "", 0, "kc-old", "", "")
	require.NoError(t, err)
	assert.Len(t, *orders, 1)
}

func TestRedeemCoupon_ChargeOn_HelphaverRefused(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, chargeOnCoupon("COURSE-HHHHH"))
	insertHHGrant(t, db, ctx, "kc-hh", -time.Hour, 24*time.Hour)

	_, err := db.RedeemCoupon(ctx, "kc-hh", "COURSE-HHHHH", "IL")
	assert.ErrorIs(t, err, common.ErrCouponHelphaver)

	// Only the pay-at-course-end coupon is refused: a plain one still redeems.
	mustCreate(t, db, ctx, percentCoupon("PLAIN-HHHHH", 3, 10))
	_, err = db.RedeemCoupon(ctx, "kc-hh", "PLAIN-HHHHH", "IL")
	assert.NoError(t, err)
}

// The coupon-months cases: a coupon prices a payment made inside its calendar
// months only, a pay-later order's retried first charge included.

// manualOrder is a paid manual membership payment for quantity months.
func manualOrder(accountID int, paymentDate time.Time, quantity int) Order {
	o := renewableOrder(accountID, common.OrderStatusPaid, paymentDate)
	o.Type = null.StringFrom(common.OrderTypeRegular)
	o.Quantity = null.IntFrom(quantity)
	return o
}

// endMonths makes kc's coupon months have ended yesterday, after a charge day 3 days ago.
func endMonths(t *testing.T, db *OrdersDB, ctx context.Context, kc string) {
	t.Helper()
	_, err := db.pool.Exec(ctx, `UPDATE coupon_redemptions SET benefit_start = now() - interval '1 month',
		benefit_end = now() - interval '1 day' WHERE keycloak_id = $1`, kc)
	require.NoError(t, err)
}

func couponPriced(t *testing.T, db *OrdersDB, ctx context.Context, kc string) bool {
	t.Helper()
	got, err := db.GetActiveCouponRedemptions(ctx, kc)
	require.NoError(t, err)
	return len(got) == 1
}

// Cases 1, 2a, 2b: a payment inside the months gets the coupon price, a later
// one (a late manual payment too) the full price.
func TestCouponMonths_PricedInsideTheMonthsOnly(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, percentCoupon("PLAIN-AAAAA", 3, 10))
	automatic := accountForKey(t, db, ctx, "kc-automatic")
	insertOrder(t, db, ctx, renewableOrder(automatic, common.OrderStatusPaid, time.Now()), "kc-automatic")
	manual := accountForKey(t, db, ctx, "kc-manual")
	insertOrder(t, db, ctx, manualOrder(manual, time.Now(), 1), "kc-manual")

	for _, kc := range []string{"kc-automatic", "kc-manual"} {
		t.Run(kc, func(t *testing.T) {
			_, err := db.RedeemCoupon(ctx, kc, "PLAIN-AAAAA", "IL")
			require.NoError(t, err)
			assert.True(t, couponPriced(t, db, ctx, kc), "inside the months")
			endMonths(t, db, ctx, kc)
			assert.False(t, couponPriced(t, db, ctx, kc), "after the months")
		})
	}
}

// Case 3a: once the first charge succeeded, a payment after the months is at full price.
func TestCouponMonths_FirstChargePaid_NoPriceAfterTheMonths(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-student", time.Now().AddDate(0, 0, -3), true)
	endMonths(t, db, ctx, "kc-student")
	_, err := db.pool.Exec(ctx, `UPDATE orders SET "Status" = $1 WHERE id = $2`, common.OrderStatusPaid, orderID)
	require.NoError(t, err)

	assert.False(t, couponPriced(t, db, ctx, "kc-student"))
}

// Cases 3b and 6: a 1-month coupon charged late in the month; its declined first
// charge is still retried after the month ends, at the full price as any late payment.
func TestCouponMonths_DeclinedFirstCharge_RetriedAtFullPricePastTheMonths(t *testing.T) {
	db, ctx := newTestDB(t)
	retrying := scheduledOrder(t, db, ctx, "kc-retrying", time.Now().AddDate(0, 0, -3), true)
	endMonths(t, db, ctx, "kc-retrying")

	assert.False(t, couponPriced(t, db, ctx, "kc-retrying"))
	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.Empty(t, closed)
	due, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(retrying)}, due)
}

// A charge day after the coupon months never had the coupon price: the order is closed.
func TestCouponMonths_ChargeDayAfterTheMonths_Closed(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-student", time.Now().AddDate(0, 0, -3), true)
	_, err := db.pool.Exec(ctx, `UPDATE coupon_redemptions SET benefit_start = now() - interval '1 month',
		benefit_end = now() - interval '4 days' WHERE keycloak_id = 'kc-student'`)
	require.NoError(t, err)

	assert.False(t, couponPriced(t, db, ctx, "kc-student"))
	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(orderID)}, closed)
}

// Case 4: a 2-month coupon's declined first charge is retried inside its months.
func TestCouponMonths_DeclinedFirstCharge_RetriedInsideTheMonths(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-student", time.Now().AddDate(0, 0, -3), true)
	_, err := db.pool.Exec(ctx, `UPDATE coupon_redemptions SET benefit_start = now() - interval '1 month',
		benefit_end = now() + interval '1 month' WHERE keycloak_id = 'kc-student'`)
	require.NoError(t, err)

	assert.True(t, couponPriced(t, db, ctx, "kc-student"))
	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.Empty(t, closed)
	due, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(orderID)}, due)
}

// Case 5 (and a manual member, case 7's other half): a member who already pays
// gets the pay-later coupon on their own payments inside the months, with no
// retry days past them, since no first charge of theirs is retried.
func TestCouponMonths_PayingMemberWithPayLaterCoupon_NoPricePastTheMonths(t *testing.T) {
	db, ctx := newTestDB(t)
	automatic := accountForKey(t, db, ctx, "kc-automatic")
	insertOrder(t, db, ctx, renewableOrder(automatic, common.OrderStatusPaid, time.Now()), "kc-automatic")
	manual := accountForKey(t, db, ctx, "kc-manual")
	insertOrder(t, db, ctx, manualOrder(manual, time.Now(), 1), "kc-manual")

	for _, kc := range []string{"kc-automatic", "kc-manual"} {
		t.Run(kc, func(t *testing.T) {
			courseRedemption(t, db, ctx, kc, time.Now().AddDate(0, 0, -3))
			assert.True(t, couponPriced(t, db, ctx, kc), "inside the months")
			endMonths(t, db, ctx, kc)
			assert.False(t, couponPriced(t, db, ctx, kc), "after the months, though within the retry days")
		})
	}
}

// Case 7: a manual member whose paid months have not ended already pays; one
// whose months ended signs up like anyone else.
func TestCreateScheduledOrder_ManualMember(t *testing.T) {
	db, ctx := newTestDB(t)
	mustCreate(t, db, ctx, chargeOnCoupon("COURSE-MANUAL"))
	manual := func(kc string, o func(accountID int) Order) {
		insertOrder(t, db, ctx, o(accountForKey(t, db, ctx, kc)), kc)
		_, err := db.RedeemCoupon(ctx, kc, "COURSE-MANUAL", "IL")
		require.NoError(t, err)
	}
	manual("kc-covered", func(id int) Order { return manualOrder(id, time.Now().AddDate(0, 0, -10), 1) })
	manual("kc-prepaid", func(id int) Order { return manualOrder(id, time.Now().AddDate(0, -2, 0), 3) })
	manual("kc-attached", func(id int) Order { // paid early: its month starts when the previous one ends
		o := manualOrder(id, time.Now().AddDate(0, -1, -5), 1)
		o.StartingDate = null.TimeFrom(time.Now().AddDate(0, 0, -5))
		return o
	})
	manual("kc-ended", func(id int) Order { return manualOrder(id, time.Now().AddDate(0, -2, 0), 1) })

	for _, kc := range []string{"kc-covered", "kc-prepaid", "kc-attached"} {
		_, err := db.CreateScheduledOrder(ctx, scheduledReq(kc))
		assert.ErrorIs(t, err, common.ErrCouponActiveMember, kc)
	}
	_, err := db.CreateScheduledOrder(ctx, scheduledReq("kc-ended"))
	assert.NoError(t, err)
}

// Case 7: still covered by a manual payment on the charge day, the order is
// closed instead of charging those days twice.
func TestCloseStaleScheduledOrders_ManualMemberStillCovered(t *testing.T) {
	db, ctx := newTestDB(t)
	orderID := scheduledOrder(t, db, ctx, "kc-manual", time.Now().Add(-time.Hour), true)
	order, err := db.GetOrderByID(ctx, uint(orderID))
	require.NoError(t, err)
	insertOrder(t, db, ctx, manualOrder(order.AccountID.Int, time.Now().AddDate(0, 0, -10), 1), "kc-manual")

	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(orderID)}, closed)
}

// A member who became a helphaver after registering keeps the grant: the order
// is closed on the charge day, not charged (the payment would cancel the grant).
func TestCloseStaleScheduledOrders_HelphaverMeanwhile(t *testing.T) {
	db, ctx := newTestDB(t)
	helphaver := scheduledOrder(t, db, ctx, "kc-helphaver", time.Now().Add(-time.Hour), true)
	insertHHGrant(t, db, ctx, "kc-helphaver", -time.Hour, 24*time.Hour)
	ended := scheduledOrder(t, db, ctx, "kc-ended", time.Now().Add(-time.Hour), true)
	insertHHGrant(t, db, ctx, "kc-ended", -48*time.Hour, -2*time.Hour)

	closed, err := db.CloseStaleScheduledOrders(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(helphaver)}, closed)
	due, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []uint{uint(ended)}, due, "a grant that ended before the charge day doesn't stop it")
}

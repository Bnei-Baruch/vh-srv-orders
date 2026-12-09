package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/api/middleware"
	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/events/eventstest"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// courseEnd is a charge day on the 10th of next month.
func courseEnd() time.Time {
	n := time.Now().UTC()
	return time.Date(n.Year(), n.Month()+1, 10, 0, 0, 0, 0, time.UTC)
}

// createCourseCoupon creates a pay-at-course-end coupon whose redemption closes
// the day before courseEnd.
func createCourseCoupon(t *testing.T, a *App) (id int, code string) {
	t.Helper()
	req := percentCreateReq("COURSE", 50, 3, 25)
	req.ChargeOn = courseEnd().Format("2006-01-02")
	req.RedeemUntil = courseEnd().AddDate(0, 0, -1).Format("2006-01-02")
	return createCoupon(t, a, req)
}

func registerScheduled(t *testing.T, a *App, expectedCode int) gin.H {
	t.Helper()
	return POST(t, a, "/v2/transaction/scheduled", repo.RequestOrder{
		Currency:      null.StringFrom(common.CurrencyNIS),
		Organization:  null.StringFrom("ben2"),
		OrderLanguage: null.StringFrom(common.OrderLanguageEnglish),
	}, expectedCode)
}

func saveCard(t *testing.T, a *App, orderID int, exp string, expectedCode int) gin.H {
	t.Helper()
	return POST(t, a, "/v2/order/update_token", repo.RequestUpdateToken{
		CardExp: exp, CardNumber: "1234123412341234", OrderId: orderID,
		ParamX: fmt.Sprintf("new_token_%d", orderID), Token: "TOKEN",
	}, expectedCode)
}

// A card must last through the retries after the charge day, not just that day.
func TestScheduled_SaveCard_CoversRetryDays(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ensureUserAccount(t, a)
	_, code := createCourseCoupon(t, a)
	POST(t, a, "/v2/coupon/redeem", map[string]string{"code": code}, http.StatusCreated)
	orderID := int(registerScheduled(t, a, http.StatusCreated)["data"].(map[string]interface{})["ID"].(float64))
	day := courseEnd().AddDate(0, 0, 15) // the 25th: retries run into next month
	_, err := a.testPool(t).Exec(context.Background(), `UPDATE orders SET starting_date = $1 WHERE id = $2`, day, orderID)
	require.NoError(t, err)

	got := saveCard(t, a, orderID, day.Format("0106"), http.StatusBadRequest)
	assert.Equal(t, common.CodeCardExpiresTooSoon, got["code"])
	saveCard(t, a, orderID, day.AddDate(0, 1, 0).Format("0106"), http.StatusOK)
}

func TestScheduled_RedeemRegisterSaveCardCancel(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ensureUserAccount(t, a)
	_, code := createCourseCoupon(t, a)

	got := POST(t, a, "/v2/coupon/redeem", map[string]string{"code": code}, http.StatusCreated)
	assert.Equal(t, courseEnd().Format("2006-01-02"), got["data"].(map[string]interface{})["charge_on"],
		"the page learns it must save a card next")
	again := POST(t, a, "/v2/coupon/redeem", map[string]string{"code": code}, http.StatusConflict)
	assert.Equal(t, courseEnd().Format("2006-01-02"), again["charge_on"], "a second try may resume registering")

	order := registerScheduled(t, a, http.StatusCreated)["data"].(map[string]interface{})
	orderID := int(order["ID"].(float64))
	assert.Equal(t, common.OrderStatusScheduled, order["Status"])

	beforeCharge := courseEnd().AddDate(0, -1, 0).Format("0106")
	got = saveCard(t, a, orderID, beforeCharge, http.StatusBadRequest)
	assert.Equal(t, common.CodeCardExpiresTooSoon, got["code"])
	saveCard(t, a, orderID, courseEnd().Format("0106"), http.StatusOK)

	mine := GET(t, a, "/v2/orders?status=scheduled", http.StatusOK)["data"].([]interface{})
	require.Len(t, mine, 1, "the member's page finds the registration before any monthly run")

	path := "/v2/order/" + strconv.Itoa(orderID) + "/cancel-scheduled"
	POST(t, a, path, nil, http.StatusOK)
	POST(t, a, path, nil, http.StatusNotFound)
}

func TestScheduled_Redeem_Helphaver_Refused(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ensureUserAccount(t, a)
	_, code := createCourseCoupon(t, a)
	ctx := context.Background()
	var requestID int
	require.NoError(t, a.testPool(t).QueryRow(ctx,
		`INSERT INTO hh_requests (keycloak_id, type, requested_pct, months, status) VALUES ($1, $2, 100, 6, $3) RETURNING id`,
		USER_KEY, common.HHGrantTypeOther, common.HHRequestStatusApproved).Scan(&requestID))
	_, err := a.testPool(t).Exec(ctx,
		`INSERT INTO hh_grants (request_id, keycloak_id, type, discount_pct, start_date, end_date)
		 VALUES ($1, $2, $3, 100, now() - interval '1 hour', now() + interval '1 day')`,
		requestID, USER_KEY, common.HHGrantTypeOther)
	require.NoError(t, err)

	got := POST(t, a, "/v2/coupon/redeem", map[string]string{"code": code}, http.StatusConflict)
	assert.Equal(t, common.CodeCouponHelphaver, got["code"])
}

func TestScheduled_Register_WithoutCourseCoupon(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ensureUserAccount(t, a)

	got := registerScheduled(t, a, http.StatusBadRequest)
	assert.Equal(t, common.CodeNoScheduledCoupon, got["code"])
}

// Staff don't register on a member's behalf.
func TestScheduled_Register_StaffForOthers_Forbidden(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	r := httptest.NewRequest(http.MethodPost, "/v2/transaction/scheduled", requestBody(t, repo.RequestOrder{Email: null.StringFrom("member@example.com")}))
	claims := &middleware.IDTokenClaims{Sub: USER_KEY, RealmAccess: middleware.Roles{Roles: []string{common.RoleRoot}}}
	w := httptest.NewRecorder()
	a.gEngine.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), common.CtxAuthClaims, claims)))
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
}

// vh-srv-profile's membership cancel PATCHes every order of the member to cancelled: a registration is withdrawn
// (a due one too, its retries stopped) and stays scheduled_cancelled; other PATCHes stay refused.
func TestScheduled_PatchCancelled_Withdraws(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ensureUserAccount(t, a)
	_, code := createCourseCoupon(t, a)
	POST(t, a, "/v2/coupon/redeem", map[string]string{"code": code}, http.StatusCreated)
	orderID := int(registerScheduled(t, a, http.StatusCreated)["data"].(map[string]interface{})["ID"].(float64))
	path := "/v2/order/" + strconv.Itoa(orderID)
	ctx := context.Background()
	_, err := a.testPool(t).Exec(ctx, `UPDATE orders SET starting_date = now() - interval '1 day' WHERE id = $1`, orderID)
	require.NoError(t, err, "in its retry days")

	do(t, a, "PATCH", path, map[string]interface{}{"Amount": 1}, http.StatusConflict, DoOptions{isRoot: true})
	for _, staff := range []bool{false, true} {
		t.Run("staff="+strconv.FormatBool(staff), func(t *testing.T) {
			do(t, a, "PATCH", path, map[string]string{"Status": common.OrderStatusCancelled}, http.StatusOK, DoOptions{isRoot: staff})
			var status string
			require.NoError(t, a.testPool(t).QueryRow(ctx, `SELECT "Status" FROM orders WHERE id = $1`, orderID).Scan(&status))
			assert.Equal(t, common.OrderStatusScheduledCancelled, status)
		})
	}
}

// One with an unsettled charge waits for billing reconcile.
func TestScheduled_PatchCancelled_UnsettledCharge_Conflict(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ensureUserAccount(t, a)
	_, code := createCourseCoupon(t, a)
	POST(t, a, "/v2/coupon/redeem", map[string]string{"code": code}, http.StatusCreated)
	orderID := int(registerScheduled(t, a, http.StatusCreated)["data"].(map[string]interface{})["ID"].(float64))
	_, err := a.testPool(t).Exec(context.Background(),
		`INSERT INTO payments ("OrderID", "PaymentStatus") VALUES ($1, $2)`, orderID, common.PaymentStatusPending)
	require.NoError(t, err)

	do(t, a, "PATCH", "/v2/order/"+strconv.Itoa(orderID), map[string]string{"Status": common.OrderStatusCancelled},
		http.StatusConflict, DoOptions{isRoot: true})
	POST(t, a, "/v2/order/"+strconv.Itoa(orderID)+"/cancel-scheduled", nil, http.StatusConflict)
}

func TestScheduled_PatchIntoScheduled_Refused(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ctx := eventstest.WithTestEventBuilder(t, context.Background())
	accountID, err := a.repo.CreateAccount(ctx, repo.Account{UserKey: null.StringFrom("someone-else")})
	require.NoError(t, err)
	var orderID int
	require.NoError(t, a.testPool(t).QueryRow(ctx,
		`INSERT INTO orders ("AccountID", "Amount", "Status") VALUES ($1, 10, $2) RETURNING id`,
		accountID, common.OrderStatusPaid).Scan(&orderID))
	for _, status := range []string{common.OrderStatusScheduled, common.OrderStatusScheduledCancelled} {
		t.Run(status, func(t *testing.T) {
			do(t, a, "PATCH", "/v2/order/"+strconv.Itoa(orderID), map[string]string{"Status": status},
				http.StatusConflict, DoOptions{isRoot: true})
		})
	}
}

// A legacy order with a NULL "Amount" (8 in prod) can still be patched: the course guard reads only its status.
func TestOrders_PatchNullAmount_Allowed(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ctx := eventstest.WithTestEventBuilder(t, context.Background())
	accountID, err := a.repo.CreateAccount(ctx, repo.Account{UserKey: null.StringFrom("someone-else")})
	require.NoError(t, err)
	var orderID int
	require.NoError(t, a.testPool(t).QueryRow(ctx,
		`INSERT INTO orders ("AccountID", "Amount", "Status") VALUES ($1, NULL, $2) RETURNING id`,
		accountID, common.OrderStatusPaid).Scan(&orderID))
	do(t, a, "PATCH", "/v2/order/"+strconv.Itoa(orderID), map[string]string{"Status": common.OrderStatusCancelled},
		http.StatusOK, DoOptions{isRoot: true})
}

func TestScheduled_Cancel_SomeoneElsesOrder_NotFound(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ctx := eventstest.WithTestEventBuilder(t, context.Background())
	accountID, err := a.repo.CreateAccount(ctx, repo.Account{UserKey: null.StringFrom("someone-else")})
	require.NoError(t, err)
	var orderID int
	require.NoError(t, a.testPool(t).QueryRow(ctx,
		`INSERT INTO orders ("AccountID", "Amount", "Status", starting_date)
			VALUES ($1, 0, $2, now() + interval '30 days') RETURNING id`,
		accountID, common.OrderStatusScheduled).Scan(&orderID))

	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v2/order/"+strconv.Itoa(orderID)+"/cancel-scheduled", nil)
	r = r.WithContext(context.WithValue(r.Context(), common.CtxAuthClaims, &middleware.IDTokenClaims{
		Sub: USER_KEY, RealmAccess: middleware.Roles{Roles: []string{"user"}},
	}))
	a.gEngine.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestCoupon_ChargeOn_LockedAfterRedemption(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ensureUserAccount(t, a)
	id, code := createCourseCoupon(t, a)
	POST(t, a, "/v2/coupon/redeem", map[string]string{"code": code}, http.StatusCreated)

	later := courseEnd().AddDate(0, 0, 7).Format("2006-01-02")
	got := PATCH_ROOT(t, a, "/v2/coupon/"+strconv.Itoa(id), couponUpdateReq{ChargeOn: &later}, http.StatusBadRequest)
	assert.Contains(t, got["error"], "charge day")
}

func TestCoupon_ChargeOn_RedeemUntilAfterIt_Rejected(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	req := percentCreateReq("COURSE", 50, 3, 25)
	req.ChargeOn = courseEnd().Format("2006-01-02")
	req.RedeemUntil = courseEnd().Format("2006-01-02") // inclusive: redeemable on the charge day itself

	got := POST_ROOT(t, a, "/v2/coupon/", req, http.StatusBadRequest)
	assert.Contains(t, got["error"], "redeem_until must be before charge_on")
}

func TestCoupon_ChargeOn_Started_Rejected(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	req := percentCreateReq("COURSE", 50, 3, 25)
	req.ChargeOn = time.Now().UTC().Format("2006-01-02") // today's UTC day has already started
	req.RedeemUntil = ""

	got := POST_ROOT(t, a, "/v2/coupon/", req, http.StatusBadRequest)
	assert.Contains(t, got["error"], "charge_on must be after today (UTC)")
}

func TestCardValidOn(t *testing.T) {
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	assert.True(t, cardValidOn("1226", day), "good through the end of its month")
	assert.True(t, cardValidOn("0127", day))
	assert.False(t, cardValidOn("1126", day))
	assert.False(t, cardValidOn("", day))
	assert.False(t, cardValidOn("13xx", day))
}

func TestScheduled_Cancel_UnknownOrder_NotFound(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)

	POST(t, a, "/v2/order/999999/cancel-scheduled", nil, http.StatusNotFound)
}

func TestOrders_MineOrUserKey_LimitsStaffList(t *testing.T) {
	a := NewTestApp(t)
	defer CloseTestApp(a)
	ensureUserAccount(t, a)
	_, code := createCourseCoupon(t, a)
	POST(t, a, "/v2/coupon/redeem", map[string]string{"code": code}, http.StatusCreated)
	registerScheduled(t, a, http.StatusCreated)
	var otherAccount int
	pool := a.testPool(t)
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO accounts ("Email", "UserKey") VALUES ('other@example.com', 'kc-other') RETURNING id`).Scan(&otherAccount))
	// Stamped a second back: with no to-date the list bounds updated_at by the
	// app's time.Now(), and a database clock slightly ahead hid the row.
	_, err := pool.Exec(context.Background(), `INSERT INTO orders ("AccountID", "Status", "Amount", "Type", "ProductType", updated_at)
		VALUES ($1, 'scheduled', 0, 'recurring', 'globalmembership', now() - interval '1 second')`, otherAccount)
	require.NoError(t, err)

	all := do(t, a, "GET", "/v2/orders?status=scheduled", nil, http.StatusOK, DoOptions{isRoot: true})["data"].([]interface{})
	assert.Len(t, all, 2, "staff see everyone's")
	mine := do(t, a, "GET", "/v2/orders?status=scheduled&mine=true", nil, http.StatusOK, DoOptions{isRoot: true})["data"].([]interface{})
	assert.Len(t, mine, 1, "their own page sees only theirs")
	member := do(t, a, "GET", "/v2/orders?status=scheduled&user-key=kc-other", nil, http.StatusOK, DoOptions{isRoot: true})["data"].([]interface{})
	require.Len(t, member, 1, "user-key: only that member's")
	assert.EqualValues(t, otherAccount, member[0].(map[string]interface{})["AccountID"])
}

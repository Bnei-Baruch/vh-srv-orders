package api

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

func (o *OrdersAPI) handleV2OrderCreate(c *gin.Context) {
	// Orders are the system's: checkout creates them through the transaction
	// endpoints. Whoever creates one here sets its Status, PaymentDate and card.
	if !o.HasAnyRole(c, common.RoleRoot, common.RoleAdmin) {
		return
	}

	var req repo.Order
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.AccountID.IsZero() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing AccountID"})
		return
	}

	orderID, err := o.repo.CreateV2Order(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, common.ErrInvalidValues) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		} else {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.CreateV2Order: %w", err))
		}
		return
	}

	c.JSON(http.StatusCreated, gin.H{"message": "Created!", "data": orderID, "success": true})
}

func (o *OrdersAPI) handleOrderDeleteByID(c *gin.Context) {
	if !o.HasAnyRole(c, common.RoleRoot, common.RoleAdmin) {
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid id! Accepted value is INTEGER", "success": false})
		return
	}

	err = o.repo.SoftDeleteOrderByID(c.Request.Context(), id)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.SoftDeleteOrderByID: %w", err))
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Deleted!", "success": true})
}

func (o *OrdersAPI) handleOrderUpdateByID(c *gin.Context) {

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid id! Accepted value is INTEGER", "success": false})
		return
	}

	isAuthUser, isAdmin, keycloakId := o.isAuthUserOrHasAnyRole(c, common.RoleAdmin, common.RoleRoot)
	if !isAuthUser {
		return
	}

	var req repo.Order
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !isAdmin {
		if !ownerMayPatch(req) {
			c.JSON(http.StatusForbidden, gin.H{"error": "an order's owner may change only Amount and Currency, or set Status to cancelled"})
			return
		}
		account, err := o.repo.GetAccountForOrderID(c.Request.Context(), uint(id))
		if err != nil {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.GetAccountForOrderID: %w", err))
			return
		}
		if account.UserKey.String != keycloakId {
			c.Status(http.StatusForbidden)
			return
		}
	}
	if o.refuseCoursePatch(c, id, req) {
		return
	}

	err = o.repo.PatchOrderByID(c.Request.Context(), req, id)
	if err != nil {
		if errors.Is(err, common.ErrInvalidValues) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		} else if errors.Is(err, common.ErrNoRowsAffected) {
			c.Status(http.StatusNotFound)
		} else {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.PatchOrderByID: %w", err))
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Updated!", "success": true})
}

// ownerMayPatch reports whether a non-admin owner's PATCH touches only Amount
// and Currency, which vh-payment's update-payment page sends, and Status set to
// "cancelled", which profile's membership cancellation sends with the member's
// token. Every other field is the system's: AccountID and card_details_id
// decide whose card billing charges, and PaymentDate and the rest decide
// whether it charges.
func ownerMayPatch(req repo.Order) bool {
	if req.Status.Valid && req.Status.String != common.OrderStatusCancelled {
		return false
	}
	v := reflect.ValueOf(req)
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		if name == "Amount" || name == "Currency" || name == "Status" || v.Field(i).Kind() != reflect.Struct {
			continue
		}
		if valid := v.Field(i).FieldByName("Valid"); valid.IsValid() && valid.Bool() {
			return false
		}
	}
	return true
}

func (o *OrdersAPI) handleOrderGetByID(c *gin.Context) {

	isAuthUser, isAdmin, keycloakId := o.isAuthUserOrHasAnyRole(c, common.RoleAdmin, common.RoleRoot)
	if !isAuthUser {
		return
	}

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid id! Accepted value is INTEGER", "success": false})
		return
	}
	if !isAdmin {
		account, err := o.repo.GetAccountForOrderID(c.Request.Context(), uint(id))
		if err != nil {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.GetAccountForOrderID: %w", err))
			return
		}
		if account.UserKey.String != keycloakId {
			c.Status(http.StatusForbidden)
			return
		}
	}

	order, err := o.repo.GetOrderByID(c.Request.Context(), uint(id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.Status(http.StatusNotFound)
		} else {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.GetOrderByID: %w", err))
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Fetched!", "data": order, "success": true})
}

func (o *OrdersAPI) handleOrdersUpdateToken(c *gin.Context) {
	var (
		req repo.RequestUpdateToken
		err error
	)
	if err = c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.ParamX != fmt.Sprintf("new_token_%s", strconv.Itoa(req.OrderId)) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "wrong ParamX"})
		return
	}

	order, err := o.repo.GetOrderByID(c.Request.Context(), uint(req.OrderId))
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.GetOrderByID: %w", err))
		return
	}

	if !o.isUserOrHasAnyRole(c, strconv.Itoa(order.AccountID.Int), common.RoleRoot, common.RoleAdmin) {
		return
	}

	// A pay-at-course-end order is first charged on its starting date and retried
	// for ScheduledRetryDays, so the card must last through the retries.
	if order.Status.String == common.OrderStatusScheduled &&
		!cardValidOn(req.CardExp, order.StartingDate.Time.AddDate(0, 0, common.ScheduledRetryDays)) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "the card expires before the first charge", "code": common.CodeCardExpiresTooSoon})
		return
	}

	if err = o.repo.UpdateOrdersToken(c.Request.Context(), req); err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.UpdateOrdersToken: %w", err))
		return
	}
	o.renewCardPages.forget(req.ParamX)

	c.JSON(http.StatusOK, gin.H{"message": "Updated!", "success": true})
}

func (o *OrdersAPI) handleOrderFetch(c *gin.Context) {
	isAuthUser, isAdmin, keycloakId := o.isAuthUserOrHasAnyRole(c, common.RoleAdmin, common.RoleRoot)
	if !isAuthUser {
		return
	}

	skip := c.Query("skip")
	limit := c.Query("limit")
	fromDate := c.Query("from-date")
	toDate := c.Query("to-date")
	productType := c.Query("product-type")
	currency := c.Query("currency")
	status := c.Query("status")
	organisation := c.Query("org")
	email := c.Query("email")
	evaluateMembership := c.Query("evaluate-membership")
	accountID := c.Query("account-id")
	orderByPaymentDate := c.Query("o-payment-date")

	if orderByPaymentDate != "" && orderByPaymentDate != "desc" && orderByPaymentDate != "asc" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid o-created-at value! Accepted values are desc for descending & asc for ascending"})
		return
	}

	if evaluateMembership != "" && evaluateMembership != "true" && evaluateMembership != "false" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid active-membership value! Accepted values are true or false"})
		return
	}

	var (
		intAccountID   int
		fromDateParsed *time.Time
		toDateParsed   time.Time
		err            error
	)

	if fromDate != "" {
		t, err := time.Parse(time.RFC3339, fromDate)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid from-date"})
			return
		}
		fromDateParsed = &t
	}

	if toDate != "" {
		toDateParsed, err = time.Parse(time.RFC3339, toDate)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid to-date"})
			return
		}
	} else {
		toDateParsed = time.Now()
	}

	if skip == "" {
		skip = "0"
	}

	if limit == "" {
		limit = "10"
	}

	intSkip, err := strconv.Atoi(skip)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid skip value! Accepted value is INTEGER", "success": false})
		return
	}

	intLimit, err := strconv.Atoi(limit)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid limit value! Accepted value is INTEGER", "success": false})
		return
	}
	if accountID != "" {
		intAccountID, err = strconv.Atoi(accountID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid account-id value! Accepted value is INTEGER", "success": false})
			return
		}
	} else {
		intAccountID = 0
	}
	// Staff see everyone's orders, unless they ask for their own (mine=true) or one member's (user-key).
	if isAdmin && c.Query("mine") != "true" {
		keycloakId = c.Query("user-key")
	}

	orders, err := o.repo.GetAllOrders(c.Request.Context(), intSkip, intLimit, fromDateParsed, &toDateParsed, productType,
		currency, status, organisation, email, intAccountID, keycloakId, evaluateMembership, orderByPaymentDate)

	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.GetAllOrders: %w", err))
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Fetched!", "data": orders, "success": true})
}

func (o *OrdersAPI) handleCreateOffline(c *gin.Context) {
	if !o.HasAnyRole(c, common.RoleRoot, common.RoleAdmin) {
		return
	}
	var req repo.OfflinePaymentRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"Error": err.Error(), "success": false})
		return
	}
	if req.KeycloakID.String == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing KeycloakID.", "success": false})
		return
	}
	if !req.Currency.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing Currency.", "success": false})
		return
	}
	if !req.PaymentMethod.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing PaymentMethod.", "success": false})
		return
	}
	if !req.PaymentDate.Valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Missing PaymentDate.", "success": false})
		return
	}
	if req.Amount <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Amount must be postive and not zero.", "success": false})
		return
	}
	if req.Quantity < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "The quantity must be a minimum of one.", "success": false})
		return
	}

	accountID, err := o.repo.GetOrCreateAccountFromProfile(c.Request.Context(), req.KeycloakID.String)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "The given KeycloakID is not found.", "success": false})
		} else {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.GetAccountIDByKeycloakID: %w", err))
		}
		return
	}

	order := repo.Order{
		Type:          null.StringFrom(common.OrderTypeRegular),
		ProductType:   null.StringFrom(common.ProductTypeGlobalMembership),
		AccountID:     null.IntFrom(accountID),
		Amount:        null.Float64From(req.Amount),
		Currency:      req.Currency,
		SKU:           null.StringFrom(common.ProductSKU40037),
		Status:        null.StringFrom(common.OrderStatusPaid),
		OrderLanguage: req.Language,
		PaymentDate:   req.PaymentDate,
		Quantity:      null.IntFrom(req.Quantity),
		Note:          req.Note,
	}
	orderId, err := o.repo.CreateV2Order(c.Request.Context(), order)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.CreateV2Order: %w", err))
		return
	}

	payment := repo.RequestOrder{
		Amount:               null.Float64From(req.Amount),
		Currency:             req.Currency,
		PaymentType:          null.StringFrom(common.PaymentTypeOffline),
		PaymentStatus:        null.StringFrom(common.PaymentStatusSuccess),
		PaymentMethod:        req.PaymentMethod,
		OfflinePaymentStatus: null.StringFrom(common.PaymentStatusSuccess),
	}

	_, err = o.repo.CreatePayment(c.Request.Context(), payment, orderId)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.CreatePayment: %w", err))
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Created!", "success": true})
}

// refuseCoursePatch answers and reports true when the PATCH touches a course registration: one is made only by
// registering and changes only through cancel-scheduled, which guards an unsettled charge and switches the card off.
// Setting it cancelled (vh-srv-profile's membership cancel) withdraws it as cancel-scheduled would.
func (o *OrdersAPI) refuseCoursePatch(c *gin.Context, id int, req repo.Order) bool {
	status, err := o.repo.GetOrderStatus(c.Request.Context(), uint(id))
	if errors.Is(err, pgx.ErrNoRows) {
		c.Status(http.StatusNotFound)
		return true
	}
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.GetOrderStatus: %w", err))
		return true
	}
	isCourse := func(s null.String) bool {
		return s.String == common.OrderStatusScheduled || s.String == common.OrderStatusScheduledCancelled
	}
	if isCourse(status) && req.Status.String == common.OrderStatusCancelled {
		var err error
		if status.String == common.OrderStatusScheduled {
			err = o.repo.CancelScheduledOrder(c.Request.Context(), id, "")
		}
		switch {
		case errors.Is(err, common.ErrScheduledUnsettled), errors.Is(err, common.ErrNoRowsAffected): // the latter: charged or closed meanwhile
			c.JSON(http.StatusConflict, gin.H{"error": common.ErrScheduledUnsettled.Error()})
		case err != nil:
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.CancelScheduledOrder: %w", err))
		default:
			c.JSON(http.StatusOK, gin.H{"message": "Updated!", "success": true})
		}
		return true
	}
	if isCourse(status) || isCourse(req.Status) {
		c.JSON(http.StatusConflict, gin.H{"error": "a course registration is made by registering and cancelled through /v2/order/:id/cancel-scheduled"})
		return true
	}
	return false
}

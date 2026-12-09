package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/gin-gonic/gin"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// handleTransactionScheduled registers the caller for the pay-at-course-end
// coupon they redeemed. It only creates the scheduled order; the page then
// saves a card on it through /transaction/hold_token (reference
// new_token_<order id>) and /order/update_token. Nothing is charged here.
func (o *OrdersAPI) handleTransactionScheduled(c *gin.Context) {
	var req repo.RequestOrder
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Only the member registers (the page they save a card on); staff only cancel.
	keycloakID, ok := o.getUserKeyFromRequest(c)
	if !ok {
		c.Status(http.StatusForbidden)
		return
	}
	if !o.isEmailOwnerOrHasAnyRole(c, req.Email.String) {
		return
	}
	req.UserKey = null.StringFrom(keycloakID)

	ord, err := o.repo.CreateScheduledOrder(c.Request.Context(), req)
	switch {
	case errors.Is(err, common.ErrNoScheduledCoupon):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "code": common.CodeNoScheduledCoupon})
	case errors.Is(err, common.ErrCouponActiveMember):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": common.CodeCouponActiveMember})
	case err != nil:
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.CreateScheduledOrder: %w", err))
	default:
		c.JSON(http.StatusCreated, gin.H{"message": "Created!", "data": ord, "success": true})
	}
}

// handleOrderCancelScheduled lets the member or back office withdraw a
// pay-at-course-end registration that was not charged yet.
func (o *OrdersAPI) handleOrderCancelScheduled(c *gin.Context) {
	isAuthUser, isAdmin, keycloakID := o.isAuthUserOrHasAnyRole(c, common.RoleAdmin, common.RoleRoot)
	if !isAuthUser {
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid id! Accepted value is INTEGER", "success": false})
		return
	}
	userKey := keycloakID
	if isAdmin {
		userKey = ""
	}

	if err := o.repo.CancelScheduledOrder(c.Request.Context(), id, userKey); err != nil {
		if errors.Is(err, common.ErrScheduledUnsettled) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		} else if errors.Is(err, common.ErrNoRowsAffected) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no cancellable scheduled order of yours with this id"})
		} else {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.CancelScheduledOrder: %w", err))
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Updated!", "success": true})
}

// cardValidOn reports whether a card with Pelecard's MMYY expiry still works
// on day: a card is good through the last day of its expiry month.
func cardValidOn(exp string, day time.Time) bool {
	expiryMonth, err := time.Parse("0106", exp)
	if err != nil {
		return false
	}
	return day.Before(expiryMonth.AddDate(0, 1, 0))
}

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/getsentry/sentry-go"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/pelecard"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/utils"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// paymentCallContext keeps the request's values but not its cancellation:
// checkout may already be opening the page (and order-and-pay has already
// written payment rows), so a caller going away must not abandon the call.
// OpenPage's client timeout bounds it instead. Same convention as the renewal
// path.
func paymentCallContext(c *gin.Context) context.Context {
	return context.WithoutCancel(c.Request.Context())
}

func (o *OrdersAPI) handleTransactionGetByID(c *gin.Context) {

	// transaction.id is int4: a larger id is a bad request, not a 500 from pgx.
	id, err := strconv.ParseInt(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid id! Accepted value is INTEGER", "success": false})
		return
	}
	isActiveUser, isAdmin, keycloakId := o.isAuthUserOrHasAnyRole(c, common.RoleAdmin, common.RoleRoot)
	if !isActiveUser {
		return
	}
	// nil: no account filter, an admin reads any transaction.
	var accountFilter *int
	if !isAdmin {
		accountId, err := o.repo.GetAccountIDByKeycloakID(c.Request.Context(), keycloakId)
		if err != nil {
			c.Status(http.StatusForbidden)
			return
		}
		accountFilter = &accountId
	}

	transaction, err := o.repo.GetTransactionById(c.Request.Context(), int(id), accountFilter)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.Status(http.StatusNotFound)
		} else {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.GetTransactionById: %w", err))
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Fetched!", "data": transaction, "success": true})
}

func (o *OrdersAPI) handleTransactionOrderAndPay(c *gin.Context) {
	var req repo.RequestOrder
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	isAuthUser, isAdmin, keycloakID := o.isAuthUserOrHasAnyRole(c, common.RoleRoot, common.RoleAdmin)
	if !isAuthUser {
		return
	}
	if !o.isEmailOwnerOrHasAnyRole(c, req.Email.String, common.RoleRoot, common.RoleAdmin) {
		return
	}
	// Non-admin callers must be priced against their own account, not one supplied via the body.
	if !isAdmin {
		req.UserKey = null.StringFrom(keycloakID)
	}
	// Offline/helphaver payments bypass price enforcement, so creating them is staff-only.
	if (req.PaymentType.String == common.PaymentTypeOffline || req.PaymentType.String == common.PaymentTypeHelpHaver) &&
		!o.HasAnyRole(c, common.RoleRoot, common.RoleAdmin) {
		return
	}

	ord, err := o.repo.CreateOrderViaTransaction(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, common.ErrInvalidValues) {
			c.Status(http.StatusBadRequest)
		} else {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.CreateOrderViaTransaction: %w", err))
		}
		return
	}

	req.PaymentStatus = null.StringFrom(common.PaymentStatusPending) // don't let anybody fool us

	if checkoutPriceEnforced(&req) && !o.enforceCheckoutPrice(c, &req, ord.AccountID.Int) {
		return
	}

	p, err := o.repo.CreatePayment(c.Request.Context(), req, ord.ID)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.CreatePayment: %w", err))
		return
	}

	if req.TerminalId.String == "" {
		if p.PaymentType.String == common.PaymentTypePelecard {
			if strings.ToLower(req.Type.String) == "recurring" {
				req.TerminalId = null.StringFrom("ben_recurring_pelecard")
			} else {
				req.TerminalId = null.StringFrom("ben_regular_pelecard")
			}
		}

		if p.PaymentType.String == common.PaymentTypeHelpHaver {
			req.TerminalId = null.StringFrom("ben_helphaver")
		}
		if p.PaymentType.String == common.PaymentTypeOffline {
			req.TerminalId = null.StringFrom("ben_offline")
		}
	}

	tran := repo.Transaction{
		OrderID:    null.IntFrom(ord.ID),
		AccountID:  ord.AccountID,
		PaymentID:  null.IntFrom(p.ID),
		TerminalID: req.TerminalId,
	}

	_, err = o.repo.CreateTransactionAndGetId(c.Request.Context(), tran)
	if err != nil {
		if errors.Is(err, fmt.Errorf("invalid body")) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		} else {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.CreateTransactionAndGetId: %w", err))
		}
		return
	}

	if (req.PaymentType.String == "offline" || req.PaymentType.String == "helphaver") && req.PaymentType.Valid {
		c.JSON(http.StatusCreated, gin.H{"Order": ord, "Payment": p})
		return
	}

	paramx := "m-" + strconv.FormatUint(uint64(p.ID), 10) + os.Getenv("SUFX")
	ordkey := "ord-" + strconv.FormatUint(uint64(ord.ID), 10) + os.Getenv("SUFX")

	errorurl := req.ErrorURL.String + "/" + ordkey + "/" + paramx
	cancelurl := req.CancelURL.String + "/" + ordkey + "/" + paramx

	extPay := pelecard.ChargeRequest{
		UserKey: ordkey,

		GoodURL:   req.SuccessURL.String,
		ErrorURL:  errorurl,
		CancelURL: cancelurl,

		Name:         req.FirstName.String + " " + req.LastName.String,
		Price:        req.Amount.Float64,
		Currency:     req.Currency.String,
		Email:        req.Email.String,
		Phone:        "+NA",
		Street:       req.Street.String,
		City:         req.City.String,
		Country:      "Undef",
		Participans:  "1",
		Details:      req.Reference.String,
		SKU:          req.SKU.String,
		VAT:          "f",
		Installments: 1,
		Language:     req.OrderLanguage.String,
		Reference:    paramx,
		Organization: req.Organization.String,
	}

	if req.TerminalId.String == "ben_dummy_pelecard" {
		c.JSON(http.StatusOK, gin.H{"url": req.SuccessURL.String + "?success=1&token=1111111111&authNo=2222222&additional_details_param_x=" + paramx +
			"&card_hebrew_name=xxxxx&confirmation_key=xxxxxxxxx&credit_card_abroad_card=1&credit_card_brand=2&credit_card_company_clearer=1&credit_card_company_issuer=0&credit_card_exp_date=0925&credit_card_number=xxxxxxxxxxxxxxxx&credit_type=1&debit_code=50&debit_currency=2&debit_total=" + strconv.FormatFloat(req.Amount.Float64, 'f', 2, 64) +
			"&debit_type=1&first_payment_total=0&fixed_payment_total=0&j_param=4&station_number=1&total_payments=1&transaction_id=xxxxx-xxxxx-xxxx-xxxx-xxxxxxxx&transaction_init_time=" + time.Now().Format("2006-01-02 15:04:05") +
			"&transaction_pelecard_id=11111111&transaction_update_time=" + time.Now().Format("2006-01-02 15:04:05") +
			"&user_key=" + ordkey + "&voucher_id=00-000-000"})
		return
	}

	utils.LogFor(c.Request.Context()).Info("payment request", slog.Any("payload", extPay))

	payload, err := json.Marshal(extPay)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("json.Marshal pelecard.ChargeRequest: %w", err))
		return
	}

	page := ""
	if req.Type.String == "recurring" {
		page = pelecard.PageTokenNew
	}
	if req.Type.String == "regular" {
		page = pelecard.PageEmvNew
	}
	if req.Reference.String == "testemv" {
		page = pelecard.PageEmvNew
	}
	if page == "" {
		utils.LogFor(c.Request.Context()).Error("no payment page for this order type", slog.String("type", req.Type.String))
		c.JSON(http.StatusOK, gin.H{"url": errorurl})
		return
	}

	resp, err := o.pages.OpenPage(paymentCallContext(c), page, payload)
	if err != nil {
		reportPageFailure(c, page, err)
		c.JSON(http.StatusOK, gin.H{"url": errorurl})
		return
	}

	body := resp.Body()

	utils.LogFor(c.Request.Context()).Info("payment response", slog.Group("response",
		slog.String("status", resp.Status()),
		slog.Any("headers", resp.Header()),
		slog.String("body", string(body))))

	// Grisha you should fix that one... seriously
	if req.Type.String == "regular" {
		// if req.Type is regular - endpoint return some ass-shit string
		// gota parse the m*fkr

		var serRes repo.OrderServiceEmvRes
		if err := json.Unmarshal(body, &serRes); err != nil {
			utils.LogFor(c.Request.Context()).Info("payment response [regular] is not structured", slog.Any("err", err))
		}

		if serRes.Status == "success" {
			c.JSON(http.StatusOK, gin.H{"url": serRes.URL})
		} else {
			var i interface{}
			if err := json.Unmarshal(body, &i); err != nil {
				utils.LogFor(c.Request.Context()).Warn("payment response [regular] json.Unmarshal", slog.Any("err", err))
				utils.SentryFor(c.Request.Context()).CaptureException(err)
			}
			c.JSON(http.StatusOK, i)
		}

	} else {
		var i interface{}
		if err := json.Unmarshal(body, &i); err != nil {
			utils.LogFor(c.Request.Context()).Warn("payment response [generic] json.Unmarshal", slog.Any("err", err))
			utils.SentryFor(c.Request.Context()).CaptureException(err)
		}
		c.JSON(http.StatusOK, i)
	}
}

func (o *OrdersAPI) handleTransactionNewToken(c *gin.Context) {
	o.openTokenPage(c, pelecard.PageEmvNewToken)
}

// handleTransactionHoldToken saves the card of a pay-at-course-end order with
// a 0.01 ILS hold on the recurring terminal the charge day uses.
func (o *OrdersAPI) handleTransactionHoldToken(c *gin.Context) {
	o.openTokenPage(c, pelecard.PageTokenAuthorize)
}

func (o *OrdersAPI) openTokenPage(c *gin.Context, page string) {
	var req repo.RequestToken
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	isAuthUser, isAdmin, keycloakID := o.isAuthUserOrHasAnyRole(c, common.RoleRoot, common.RoleAdmin)
	if !isAuthUser {
		return
	}
	// A member opens a card-update page for themselves only: external_payments
	// files the attempt and its result under this key. Staff may name anyone,
	// as in checkout.
	if !isAdmin {
		req.UserKey = null.StringFrom(keycloakID)
	}

	var phone string
	var country string
	var sku string
	var reference string
	var language string

	if req.Phone.Valid && len(req.Phone.String) > 0 {
		phone = req.Phone.String
	} else {
		phone = "+NA"
	}
	if req.Country.Valid && len(req.Country.String) > 0 {
		country = req.Country.String
	} else {
		country = "Undef"
	}
	if req.SKU.Valid && len(req.SKU.String) > 0 {
		sku = req.SKU.String
	} else {
		sku = common.ProductSKU40037
	}
	if req.Reference.Valid && len(req.Reference.String) > 0 {
		reference = req.Reference.String
	} else {
		reference = "new_token" //TBC
	}
	if req.OrderLanguage.Valid {
		language = req.OrderLanguage.String
	} else {
		language = common.OrderLanguageEnglish
	}

	extPay := repo.RequestNewToken{
		UserKey:      req.UserKey.String,
		GoodURL:      req.SuccessURL.String,
		ErrorURL:     req.ErrorURL.String,
		CancelURL:    req.CancelURL.String,
		Name:         fmt.Sprintf("%s %s", req.FirstName.String, req.LastName.String),
		Currency:     req.Currency.String,
		Email:        req.Email.String,
		Phone:        phone,
		Country:      country,
		SKU:          sku,
		VAT:          "f",
		Installments: 1,
		Language:     language,
		Reference:    reference,
		Organization: req.Organization.String,
	}

	payload, err := json.Marshal(extPay)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("json.Marshal repo.handleTransactionNewToken: %w", err))
		return
	}

	resp, err := o.pages.OpenPage(paymentCallContext(c), page, payload)
	if err != nil {
		reportPageFailure(c, page, err)
		c.JSON(http.StatusOK, gin.H{"url": req.ErrorURL})
		return
	}

	body := resp.Body()

	utils.LogFor(c.Request.Context()).Info("getToken response", slog.Group("response",
		slog.String("status", resp.Status()),
		slog.Any("headers", resp.Header()),
		slog.String("body", string(body))))
	{
		var i interface{}
		if err := json.Unmarshal(body, &i); err != nil {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("handleTransactionNewToken json.Unmarshal: %w", err))
			return
		}

		c.JSON(http.StatusOK, i)
	}
}

func (o *OrdersAPI) handleTransactionNewTokenNoCVV(c *gin.Context) {

	if !o.HasAnyRole(c, common.RoleRoot, common.RoleAdmin) {
		c.Status(http.StatusForbidden)
		return
	}

	var req repo.RequestToken
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var phone string
	var country string
	var sku string
	var reference string
	var language string

	if req.Phone.Valid && len(req.Phone.String) > 0 {
		phone = req.Phone.String
	} else {
		phone = "+NA"
	}
	if req.Country.Valid && len(req.Country.String) > 0 {
		country = req.Country.String
	} else {
		country = "Undef"
	}
	if req.SKU.Valid && len(req.SKU.String) > 0 {
		sku = req.SKU.String
	} else {
		sku = common.ProductSKU40037
	}
	if req.Reference.Valid && len(req.Reference.String) > 0 {
		reference = req.Reference.String
	} else {
		reference = "new_token_by_admin_no_cvv"
	}
	if req.OrderLanguage.Valid {
		language = req.OrderLanguage.String
	} else {
		language = common.OrderLanguageEnglish
	}

	extPay := repo.RequestNewToken{
		UserKey:      req.UserKey.String,
		GoodURL:      req.SuccessURL.String,
		ErrorURL:     req.ErrorURL.String,
		CancelURL:    req.CancelURL.String,
		Name:         fmt.Sprintf("%s %s", req.FirstName.String, req.LastName.String),
		Currency:     req.Currency.String,
		Email:        req.Email.String,
		Phone:        phone,
		Country:      country,
		SKU:          sku,
		VAT:          "f",
		Installments: 1,
		Language:     language,
		Reference:    reference,
		Organization: req.Organization.String,
	}

	payload, err := json.Marshal(extPay)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("json.Marshal repo.handleTransactionNewTokenNoCVV: %w", err))
		return
	}

	body, reused, err := o.renewCardPages.open(c.Request.Context(), reference, payload,
		func(ctx context.Context) ([]byte, bool, error) {
			resp, err := o.pages.OpenPage(ctx, pelecard.PageRenewCard, payload)
			if err != nil {
				return nil, false, err
			}
			utils.LogFor(ctx).Info("getToken response", slog.Group("response",
				slog.String("status", resp.Status()),
				slog.Any("headers", resp.Header()),
				slog.String("body", string(resp.Body()))))
			return resp.Body(), resp.IsSuccess() && json.Valid(resp.Body()), nil
		})
	if err != nil {
		// Once per failure, not once per click waiting on it.
		if !reused {
			reportPageFailure(c, pelecard.PageRenewCard, err)
		}
		c.JSON(http.StatusOK, gin.H{"url": req.ErrorURL})
		return
	}
	if reused {
		utils.LogFor(c.Request.Context()).Info("card renewal page reused",
			slog.String("reference", reference))
	}

	var i interface{}
	if err := json.Unmarshal(body, &i); err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("handleTransactionNewTokenNoCVV json.Unmarshal: %w", err))
		return
	}

	c.JSON(http.StatusOK, i)
}

func (o *OrdersAPI) handleTransactionPaid(c *gin.Context) {

	isAuthUser, isAdmin, keycloakId := o.isAuthUserOrHasAnyRole(c, common.RoleAdmin, common.RoleRoot)

	if !isAuthUser {
		return
	}

	var rp repo.RequestPaid
	if err := c.ShouldBindJSON(&rp); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if len(rp.UserKey.String) == 0 {
		utils.LogFor(c.Request.Context()).Warn("user_key is empty", slog.String("additional_details_param_x", rp.ParamX.String))
		hub := utils.SentryFor(c.Request.Context())
		hub.WithScope(func(scope *sentry.Scope) {
			scope.SetContext("transaction", sentry.Context{"additional_details_param_x": rp.ParamX.String})
			hub.CaptureMessage("OrdersAPI.handleTransactionPaid user_key is empty")
		})
		c.JSON(http.StatusBadRequest, gin.H{"error": "No order id provided in UserKey"})
		return
	}
	// Both ids must be in exactly the form this service builds for payment
	// pages (see keyID), before anything reads them. The ownership check,
	// the already-paid lookup for a return carrying an error, and UpdatePayment
	// (whose status check is the guard for every other return) each parse them;
	// if one accepted a form another refused ("ord-1-x", "ord-01"), a check
	// could miss the payment the write still found.
	orderid, err := keyID(rp.UserKey.String, "ord")
	if err == nil {
		_, err = keyID(rp.ParamX.String, "m")
	}
	if err != nil {
		utils.SentryFor(c.Request.Context()).CaptureException(err)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		return
	}
	if !isAdmin { //if user not root or admin
		account, err := o.repo.GetAccountForOrderID(c.Request.Context(), uint(orderid))
		if err != nil {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("repo.GetAccountForOrderID: %w", err))
			return
		}
		if keycloakId != account.UserKey.String {
			c.Status(http.StatusForbidden)
			return
		}
	}
	p, err := o.repo.UpdatePayment(c.Request.Context(), rp)
	if errors.Is(err, common.ErrAlreadyPaid) {
		// Confirmed already, by checkout's notify or an earlier return, and the
		// write refused to replace checkout's facts with the browser's, or a late
		// error return. Only an order an earlier confirm left unsettled is
		// finished.
		if err := o.settleConfirmed(c.Request.Context(), rp.UserKey.String, rp.ParamX.String); err != nil {
			c.Status(http.StatusInternalServerError)
			_ = c.Error(fmt.Errorf("o.settleConfirmed: %w", err))
			return
		}
		c.JSON(http.StatusOK, nil)
		return
	}
	if err != nil {
		// TODO : ask grisha to return more info on error
		utils.LogFor(c.Request.Context()).Warn("repo.UpdatePayment", slog.Any("err", err))
		utils.SentryFor(c.Request.Context()).CaptureException(err)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		return
	}
	err = o.repo.UpdateOrderAfterPayment(c.Request.Context(), *p)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		_ = c.Error(fmt.Errorf("repo.UpdateOrderAfterPayment: %w", err))
		return
	}

	c.JSON(http.StatusOK, nil)
}

// reportPageFailure records a payer who could not get a payment page. The
// handlers still answer 200 with the caller's error URL, so the Sentry
// middleware never sees it: without this, a credential that stopped working
// would turn every payer away with nothing in Sentry.
func reportPageFailure(c *gin.Context, page string, err error) {
	err = fmt.Errorf("open payment page %s: %w", page, err)
	utils.LogFor(c.Request.Context()).Error("payment page failed", slog.Any("err", err))
	utils.SentryFor(c.Request.Context()).CaptureException(err)
}

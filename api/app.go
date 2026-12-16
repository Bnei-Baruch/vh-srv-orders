package api

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/hellofresh/health-go/v5"

	sentrygin "github.com/getsentry/sentry-go/gin"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	healthnats "github.com/hellofresh/health-go/v5/checks/nats"
	healthpgx "github.com/hellofresh/health-go/v5/checks/pgx5"

	"github.com/Bnei-Baruch/vh-srv-orders/api/middleware"
	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/domain"
	"github.com/Bnei-Baruch/vh-srv-orders/events"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/profiles"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/utils"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

type App struct {
	// Concrete, with the same promoted-pgx caveat as OrdersAPI.repo. Close() in
	// Shutdown is the one pool method this type should call.
	repo                *repo.OrdersDB
	eventEmitter        events.EventEmitter
	eventListener       *profiles.EventListener
	domainEventsHandler *domain.EventsHandler
	ordersAPI           *OrdersAPI
	couponAPI           *CouponAPI
	gEngine             *gin.Engine
}

func NewApp() *App {
	return new(App)
}

func (a *App) Initialize() {
	a.initSentry()
	a.initEventEmitter()
	a.initDB()
	a.initEventListener()
	a.initGinEngine()
	a.initHealth()
}

func (a *App) initEventEmitter() {
	if common.Config.NatsUrl != "" {
		slog.Info("initializing events emitter")
		var err error
		a.eventEmitter, err = events.CreateEmitter()
		if err != nil {
			utils.LogFatal("events.CreateEmitter", slog.Any("err", err))
		}
	}
}

func (a *App) initDB() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var err error
	a.repo, err = repo.NewOrdersDB(ctx, a.eventEmitter)
	if err != nil {
		utils.LogFatal("connect to db", slog.Any("err", err))
	}

	err = repo.SyncDBStructInsertionAndMigrations()
	if err != nil {
		utils.LogFatal("db migrations", slog.Any("err", err))
	}

	slog.Info("db connected and migrated")
}

func (a *App) initEventListener() {
	if common.Config.NatsUrl != "" {
		slog.Info("initializing events listener")

		var err error
		a.eventListener, err = profiles.NewEventListener()
		if err != nil {
			utils.LogFatal("profiles.NewEventListener", slog.Any("err", err))
		}

		a.domainEventsHandler = domain.NewEventsHandler(a.repo)
		a.eventListener.RegisterHandler(a.domainEventsHandler.HandleProfilesEvent)

		if err = a.eventListener.Run(); err != nil {
			utils.LogFatal("eventListener.Run", slog.Any("err", err))
		}
	}
}

func (a *App) initSentry() {
	err := sentry.Init(sentry.ClientOptions{
		Release:          common.GitSHA,
		Environment:      common.Config.Env,
		AttachStacktrace: true,
	})
	if err != nil {
		utils.LogFatal("sentry.Init", slog.Any("err", err))
	}
}

func (a *App) initGinEngine() {
	gin.SetMode(common.Config.Mode)
	a.gEngine = gin.New()
	issuerUrl := fmt.Sprintf("%s/auth/realms/%s", common.Config.KeycloakServerUrl, common.Config.KeycloakRealm)
	tokenVerifier, err := middleware.NewFailoverOIDCTokenVerifier(issuerUrl)
	if err != nil {
		utils.LogFatal("middleware.NewFailoverOIDCTokenVerifier", slog.Any("err", err))
	}

	a.useMiddleware()
	a.initRoutes(middleware.Authentication(tokenVerifier))
}

// useMiddleware installs what every request passes through. Split from
// initGinEngine so the router snapshot test runs the same chain without
// reaching Keycloak for a token verifier.
func (a *App) useMiddleware() {
	a.gEngine.Use(
		middleware.Logging(),
		middleware.Recovery(),
		sentrygin.New(sentrygin.Options{Repanic: true}),
		middleware.Sentry(),
	)
	if gin.IsDebugging() {
		a.gEngine.Use(cors.New(cors.Config{
			AllowAllOrigins:  true,
			AllowMethods:     []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
			AllowHeaders:     []string{"Origin", "Content-Type", "Authorization"},
			ExposeHeaders:    []string{"Content-Length"},
			AllowCredentials: true,
			MaxAge:           12 * time.Hour,
		}))
	}
	a.gEngine.Use(
		middleware.EventsBuilder(),
		middleware.TokenSource(),
	)
}

// initRoutes registers the public routes, then auth, then everything else. A
// gin middleware added with Use applies only to routes registered after it, so
// the order here is what keeps every other route behind auth.
func (a *App) initRoutes(auth ...gin.HandlerFunc) {
	// Constructed here so owning a group and registering its routes are one
	// step. A route registered on a nil group compiles and starts fine, then
	// panics on the first request — this branch carried that bug while only
	// Initialize remembered and NewTestApp did not, fixed in 9cd6a5f. It never
	// left the branch.
	a.ordersAPI = NewOrdersAPI(a.repo)
	a.couponAPI = NewCouponAPI(a.repo)

	// Public: called server to server by external_payments, which has no
	// Keycloak identity here. Trusts nothing in the body; see the handler.
	a.gEngine.POST("/checkout/notify", a.ordersAPI.handleCheckoutNotify)

	a.gEngine.Use(auth...)

	// routes
	orders := a.gEngine.Group("/orders")
	{
		orders.POST("/paid", a.ordersAPI.handleTransactionPaid)     // vh-payments (deprecated in favor of PATCH /v2/transaction)
		orders.GET("/count/:filter", a.ordersAPI.handleOrdersCount) // charge (python)
		orders.POST("/flag", a.ordersAPI.handleOrdersFlag)          // charge (python)
	}

	payments := a.gEngine.Group("/payments")
	{
		payments.GET("/all/:email", a.ordersAPI.handlePaymentFetchByEmail)
		payments.GET("/payment/:paramx", a.ordersAPI.handlePaymentFetchViaParamX)
		payments.GET("/activities", a.ordersAPI.handleGetActivities)
	}

	baseV2Path := a.gEngine.Group("/v2")

	account := baseV2Path.Group("/account")
	{
		account.POST("/", a.ordersAPI.handleCreateAccount)
		account.GET("/:id", a.ordersAPI.handleGetAccount)
		account.GET("/email/:email", a.ordersAPI.handleGetAccountByEmail)
		account.PATCH("/:id", a.ordersAPI.handlePatchAccount)
		account.DELETE("/:id", a.ordersAPI.handleDeleteAccount)
		account.DELETE("/:id/hard", a.ordersAPI.handleHardDeleteAccount)
		account.POST("/merge", a.ordersAPI.handleMergeAccounts)
	}
	baseV2Path.GET("/accounts", a.ordersAPI.handleFetchAccounts)

	order := baseV2Path.Group("/order")
	{
		order.GET("/:id", a.ordersAPI.handleOrderGetByID)
		order.DELETE("/:id", a.ordersAPI.handleOrderDeleteByID)
		order.POST("/", a.ordersAPI.handleV2OrderCreate)
		order.POST("/update_token", a.ordersAPI.handleOrdersUpdateToken)
		order.POST("/offline", a.ordersAPI.handleCreateOffline)
		order.PATCH("/:id", a.ordersAPI.handleOrderUpdateByID)
		order.POST("/:id/cancel-scheduled", a.ordersAPI.handleOrderCancelScheduled)
	}
	baseV2Path.GET("/orders", a.ordersAPI.handleOrderFetch)

	payment := baseV2Path.Group("/payment")
	{
		payment.PATCH("/", a.ordersAPI.handlePaymentUpdate)
		payment.DELETE("/:id", a.ordersAPI.handlePaymentDelete)
		payment.GET("/:id", a.ordersAPI.handlePaymentFetchByID)
	}
	baseV2Path.GET("/payments", a.ordersAPI.handlePaymentFetch)

	transaction := baseV2Path.Group("/transaction")
	{
		transaction.GET("/:id", a.ordersAPI.handleTransactionGetByID)
		transaction.PATCH("/", a.ordersAPI.handleTransactionPaid)
		transaction.POST("/", a.ordersAPI.handleTransactionOrderAndPay)
		transaction.POST("/new_token", a.ordersAPI.handleTransactionNewToken)
		transaction.POST("/hold_token", a.ordersAPI.handleTransactionHoldToken)
		transaction.POST("/scheduled", a.ordersAPI.handleTransactionScheduled)
		transaction.POST("/new_token_no_cvv", a.ordersAPI.handleTransactionNewTokenNoCVV)
	}

	userCardDetails := baseV2Path.Group("/card_detail")
	{
		userCardDetails.GET("/:id", a.ordersAPI.handleCardDetailGetByID)
		userCardDetails.DELETE("/:id", a.ordersAPI.handleCardDetailSoftDeleteByID)
		userCardDetails.PATCH("/:id", a.ordersAPI.handleCardDetailUpdateByID)
		userCardDetails.POST("/", a.ordersAPI.handleCardDetailCreate)
	}
	baseV2Path.GET("/card_details", a.ordersAPI.handleCardDetailsFetchAll)

	special := baseV2Path.Group("/special")
	{
		special.DELETE("/:id", a.ordersAPI.handleSpecialDeleteById)
		special.DELETE("/delete/:keycloak_id", a.ordersAPI.handleDeleteSpecialsByKeycloakId)
		special.POST("/", a.ordersAPI.handleCreateSpecial)
		special.POST("/update", a.ordersAPI.handleSpecialUpdateKeycloakIdByEmail)
		special.GET("/email/:email", a.ordersAPI.handleSpecialGetByEmail)
		special.GET("/id/:id", a.ordersAPI.handleSpecialGetById)
		special.GET("/keycloak_id/:keycloak_id", a.ordersAPI.handleSpecialGetByKeycloakId)
		special.GET("/", a.ordersAPI.handleSpecialGetAll)
	}

	manualDiscount := baseV2Path.Group("/manual_discount")
	{
		manualDiscount.POST("/", a.ordersAPI.handleCreateOrUpdateManualDiscount)
		manualDiscount.DELETE("/:keycloak_id", a.ordersAPI.handleCancelManualDiscount)
		manualDiscount.GET("/", a.ordersAPI.handleGetAllManualDiscounts)
	}

	baseV2Path.DELETE("/hh_grant/:keycloak_id", a.ordersAPI.handleCancelHHGrant)

	hhRequest := baseV2Path.Group("/hh_request")
	{
		hhRequest.POST("/", a.ordersAPI.handleCreateHHRequest)
		hhRequest.GET("/", a.ordersAPI.handleGetAllHHRequests)
		hhRequest.POST("/:id/conclude", a.ordersAPI.handleConcludeHHRequest)
	}

	operation := baseV2Path.Group("/operation")
	{
		operation.POST("/", a.ordersAPI.handleOperationCreate)
		operation.POST("/revert", a.ordersAPI.handleOperationRevert)
	}

	pricing := baseV2Path.Group("/pricing")
	{
		pricing.GET("/monthly/:keycloak_id", a.ordersAPI.handleMonthlyPriceByKCID)
	}

	couponGroup := baseV2Path.Group("/coupon")
	{
		couponGroup.POST("/", a.couponAPI.handleCreateCoupon)
		couponGroup.GET("/", a.couponAPI.handleListCoupons)
		couponGroup.GET("/mine", a.couponAPI.handleGetMyCoupons)
		couponGroup.POST("/redeem", a.couponAPI.handleRedeemCoupon)
		couponGroup.GET("/:id/redemptions", a.couponAPI.handleGetCouponRedemptions)
		couponGroup.PATCH("/:id", a.couponAPI.handleUpdateCoupon)
		couponGroup.DELETE("/:id/redemption/:rid", a.couponAPI.handleRevokeRedemption)
	}

	a.gEngine.GET("/status/:email", a.ordersAPI.status)
}

func (a *App) initHealth() {
	h, _ := health.New(health.WithComponent(health.Component{
		Name:    common.ServiceName,
		Version: common.GitSHA,
	}), health.WithChecks(
		health.Config{
			Name:    "postgres",
			Timeout: time.Second * 5,
			Check:   healthpgx.New(healthpgx.Config{DSN: repo.GetDBURL()}),
		},
	))
	if common.Config.NatsUrl != "" {
		h.Register(health.Config{
			Name:    "nats",
			Timeout: time.Second * 5,
			Check:   healthnats.New(healthnats.Config{DSN: common.Config.NatsUrl}),
		})
	}

	a.gEngine.GET("/health", func(c *gin.Context) {
		h.HandlerFunc(c.Writer, c.Request)
	})
}

func (a *App) Run() {
	if err := a.gEngine.Run(":" + common.Config.Port); err != nil {
		utils.LogFatal("gin.Run", slog.Any("err", err))
	}
}

func (a *App) Shutdown() {
	a.repo.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.eventEmitter.Close(ctx)
	sentry.Flush(2 * time.Second)
}

func (a *App) SetEmitter(emitter events.EventEmitter) {
	a.eventEmitter = emitter
}

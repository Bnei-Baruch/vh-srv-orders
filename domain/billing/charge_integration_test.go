package billing

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/domain/pricing"
	"github.com/Bnei-Baruch/vh-srv-orders/events"
	"github.com/Bnei-Baruch/vh-srv-orders/events/eventstest"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/pelecard"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/testutil"

	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// staticChargeExecutor returns a fixed response for every Execute call.
type staticChargeExecutor struct {
	response map[string]interface{}
	err      error
}

func (s *staticChargeExecutor) Execute(_ context.Context, _ *pelecard.ChargeRequest, _ pelecard.Terminal, _ uint) (map[string]interface{}, error) {
	return s.response, s.err
}

func successExecutor() pelecard.ChargeExecutor {
	return &staticChargeExecutor{response: map[string]interface{}{"status": "success"}}
}

func declinedExecutor() pelecard.ChargeExecutor {
	return &staticChargeExecutor{response: map[string]interface{}{"status": "declined"}}
}

func gatewayErrorExecutor() pelecard.ChargeExecutor {
	return &staticChargeExecutor{err: fmt.Errorf("connection timeout")}
}

func newIntegrationDB(t *testing.T) (*repo.OrdersDB, *pgxpool.Pool, context.Context) {
	t.Helper()
	dbURL, err := testutil.NewTestOrdersDB(t, context.Background())
	require.NoError(t, err)
	db, err := repo.NewOrdersDBUrl(context.Background(), dbURL, new(events.NoopEmitter))
	require.NoError(t, err)
	pool := testutil.NewTestPool(t, dbURL)
	t.Cleanup(func() { db.Close() })
	ctx := eventstest.WithTestEventBuilder(t, context.Background())
	return db, pool, ctx
}

// setupOrderSeq makes each setupOrder account unique, so multiple orders in one
// test never collide on email or user key even with the same country.
var setupOrderSeq atomic.Int64

// setupOrder creates an account + recurring order + successful payment, returns order ID.
func setupOrder(t *testing.T, db *repo.OrdersDB, pool *pgxpool.Pool, ctx context.Context, country string) uint {
	t.Helper()

	seq := setupOrderSeq.Add(1)
	accountID, err := db.CreateAccount(ctx, repo.Account{
		Email:     null.StringFrom(fmt.Sprintf("user-%s-%d@example.com", country, seq)),
		FirstName: null.StringFrom("Test"),
		LastName:  null.StringFrom("User"),
		Street:    null.StringFrom("Main St"),
		City:      null.StringFrom("City"),
		Country:   null.StringFrom(country),
		UserKey:   null.StringFrom(fmt.Sprintf("kc-%s-%d", country, seq)),
	})
	require.NoError(t, err)

	var orderID int
	err = pool.QueryRow(ctx,
		`INSERT INTO orders ("AccountID", "Amount", "Currency", "Type", "Status", "Flag")
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		accountID, 80.0, common.CurrencyNIS, "recurring", common.OrderStatusPaid, common.OrderFlagToRenew,
	).Scan(&orderID)
	require.NoError(t, err)

	var paymentID int
	err = pool.QueryRow(ctx,
		`INSERT INTO payments ("Amount", "Currency", "PaymentStatus", "OrderID", "AuthNo", pelecard_token, success)
		 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		80.0, common.CurrencyNIS, common.PaymentStatusSuccess, orderID, "AUTH", "TOKEN", "1",
	).Scan(&paymentID)
	require.NoError(t, err)

	// payments_pelecard record required for finalization
	_, err = pool.Exec(ctx, `INSERT INTO payments_pelecard (payment_id) VALUES ($1)`, paymentID)
	require.NoError(t, err)

	return uint(orderID)
}

// readOrderState reads the current flag and status of an order.
func readOrderState(t *testing.T, pool *pgxpool.Pool, ctx context.Context, orderID uint) (flag, status string) {
	t.Helper()
	err := pool.QueryRow(ctx,
		`SELECT COALESCE("Flag",''), COALESCE("Status",'') FROM orders WHERE id=$1`, orderID,
	).Scan(&flag, &status)
	require.NoError(t, err)
	return
}

// readPaymentState reads the status and success of the LATEST payment for an order.
func readPaymentState(t *testing.T, pool *pgxpool.Pool, ctx context.Context, orderID uint) (status, success, pricingVersion string) {
	t.Helper()
	err := pool.QueryRow(ctx,
		`SELECT COALESCE("PaymentStatus",''), COALESCE(success,''), COALESCE(pricing_version,'')
		 FROM payments WHERE "OrderID"=$1 ORDER BY id DESC LIMIT 1`, orderID,
	).Scan(&status, &success, &pricingVersion)
	require.NoError(t, err)
	return
}

// ---------------------------------------------------------------------------
// processOrder — integration tests with real DB
// ---------------------------------------------------------------------------

func TestProcessOrderIntegration_SuccessfulCharge(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "US")

	data, err := db.LoadRenewalData(ctx, orderID)
	require.NoError(t, err)

	price := &pricing.ChargePrice{Amount: 20, Currency: common.CurrencyUSD, PricingVersion: "v1"}
	executor := successExecutor()

	payment, err := processOrder(ctx, db, &events.NoopEmitter{}, executor, data, price, pelecard.TokenTerminal)
	require.NoError(t, err)
	assert.Equal(t, "1", payment.Success.String)

	// Verify DB state
	flag, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)

	payStatus, paySuccess, payVersion := readPaymentState(t, pool, ctx, orderID)
	assert.Equal(t, common.PaymentStatusSuccess, payStatus)
	assert.Equal(t, "1", paySuccess)
	assert.Equal(t, "v1", payVersion)
}

func TestProcessOrderIntegration_DeclinedCharge(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "US")

	data, err := db.LoadRenewalData(ctx, orderID)
	require.NoError(t, err)

	price := &pricing.ChargePrice{Amount: 20, Currency: common.CurrencyUSD, PricingVersion: "v1"}
	executor := declinedExecutor()

	payment, err := processOrder(ctx, db, &events.NoopEmitter{}, executor, data, price, pelecard.TokenTerminal)
	require.NoError(t, err)
	assert.Equal(t, "0", payment.Success.String)

	// Order flag should NOT change (still torenew), status should be nosuccess
	flag, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagToRenew, flag)
	assert.Equal(t, common.OrderStatusNoSuccess, status)

	payStatus, paySuccess, _ := readPaymentState(t, pool, ctx, orderID)
	assert.Equal(t, common.PaymentStatusFailed, payStatus)
	assert.Equal(t, "0", paySuccess)
}

func TestProcessOrderIntegration_GatewayError(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "US")

	data, err := db.LoadRenewalData(ctx, orderID)
	require.NoError(t, err)

	price := &pricing.ChargePrice{Amount: 20, Currency: common.CurrencyUSD, PricingVersion: "v1"}
	executor := gatewayErrorExecutor()

	payment, err := processOrder(ctx, db, &events.NoopEmitter{}, executor, data, price, pelecard.TokenTerminal)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "payment gateway error")
	assert.Equal(t, "0", payment.Success.String)

	// Payment should still be written to DB with failed status
	payStatus, paySuccess, _ := readPaymentState(t, pool, ctx, orderID)
	assert.Equal(t, common.PaymentStatusFailed, payStatus)
	assert.Equal(t, "0", paySuccess)
}

func TestProcessOrderIntegration_V2PricingEvaluationInDB(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "US")

	data, err := db.LoadRenewalData(ctx, orderID)
	require.NoError(t, err)

	price := &pricing.ChargePrice{
		Amount:         35,
		Currency:       common.CurrencyUSD,
		PricingVersion: "v2",
		V2Evaluation: &pricing.V2PricingEvaluation{
			AccountID:   data.Account.ID,
			CountryCode: "US",
			FinalPrice:  pricing.Price{Amount: 35, Currency: common.CurrencyUSD},
		},
	}
	executor := successExecutor()

	_, err = processOrder(ctx, db, &events.NoopEmitter{}, executor, data, price, pelecard.TokenTerminal)
	require.NoError(t, err)

	// Verify pricing evaluation is in the DB
	var evalJSON *string
	err = pool.QueryRow(ctx,
		`SELECT pricing_evaluation::text FROM payments WHERE "OrderID"=$1 ORDER BY id DESC LIMIT 1`, orderID,
	).Scan(&evalJSON)
	require.NoError(t, err)
	require.NotNil(t, evalJSON)
	assert.Contains(t, *evalJSON, `"country_code"`)
	assert.Contains(t, *evalJSON, `US`)
	assert.Contains(t, *evalJSON, `"account_id"`)
}

func TestProcessOrderIntegration_V1NoPricingEvaluation(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "US")

	data, err := db.LoadRenewalData(ctx, orderID)
	require.NoError(t, err)

	price := &pricing.ChargePrice{Amount: 20, Currency: common.CurrencyUSD, PricingVersion: "v1"}
	executor := successExecutor()

	_, err = processOrder(ctx, db, &events.NoopEmitter{}, executor, data, price, pelecard.TokenTerminal)
	require.NoError(t, err)

	var evalJSON *string
	err = pool.QueryRow(ctx,
		`SELECT pricing_evaluation::text FROM payments WHERE "OrderID"=$1 ORDER BY id DESC LIMIT 1`, orderID,
	).Scan(&evalJSON)
	require.NoError(t, err)
	assert.Nil(t, evalJSON, "V1 should have NULL pricing_evaluation")
}

func TestProcessOrderIntegration_ResolvedPriceOverridesOrderAmount(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "US") // order has amount=80 NIS

	data, err := db.LoadRenewalData(ctx, orderID)
	require.NoError(t, err)

	// Resolve a different price
	price := &pricing.ChargePrice{Amount: 35, Currency: common.CurrencyUSD, PricingVersion: "v2"}
	executor := successExecutor()

	_, err = processOrder(ctx, db, &events.NoopEmitter{}, executor, data, price, pelecard.TokenTerminal)
	require.NoError(t, err)

	// Verify the payment has the resolved price, not the order's original amount
	var payAmount int
	var payCurrency string
	err = pool.QueryRow(ctx,
		`SELECT "Amount", "Currency" FROM payments WHERE "OrderID"=$1 ORDER BY id DESC LIMIT 1`, orderID,
	).Scan(&payAmount, &payCurrency)
	require.NoError(t, err)
	assert.Equal(t, 35, payAmount, "should use resolved price, not order's original 80 NIS")
	assert.Equal(t, common.CurrencyUSD, payCurrency)
}

// ---------------------------------------------------------------------------
// chargeWithPricing — end-to-end integration
// ---------------------------------------------------------------------------

func TestChargeWithPricingIntegration_SingleOrder(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "RU") // RU now on v2, resolved offline via offlineV2Resolver

	resolver := offlineV2Resolver(t)
	executor := successExecutor()
	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, executor)

	count, err := service.chargeWithPricing(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	flag, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)
}

func TestChargeWithPricingIntegration_TokenDeclined_EMVSucceeds(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "RU")

	resolver := offlineV2Resolver(t)

	// Executor that declines token, succeeds on EMV
	callCount := 0
	executor := &staticChargeExecutor{}
	terminalAwareExecutor := &terminalSwitchExecutor{
		onToken: &staticChargeExecutor{response: map[string]interface{}{"status": "declined"}},
		onEMV:   &staticChargeExecutor{response: map[string]interface{}{"status": "success"}},
	}
	_ = callCount
	_ = executor

	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, terminalAwareExecutor)

	count, err := service.chargeWithPricing(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	flag, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)
}

// terminalSwitchExecutor returns different results based on terminal.
type terminalSwitchExecutor struct {
	onToken pelecard.ChargeExecutor
	onEMV   pelecard.ChargeExecutor
}

func (e *terminalSwitchExecutor) Execute(ctx context.Context, req *pelecard.ChargeRequest, terminal pelecard.Terminal, orderID uint) (map[string]interface{}, error) {
	if terminal.PMX == pelecard.TokenTerminal.PMX {
		return e.onToken.Execute(ctx, req, terminal, orderID)
	}
	return e.onEMV.Execute(ctx, req, terminal, orderID)
}

func TestChargeWithPricingIntegration_MultipleOrders(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	order1 := setupOrder(t, db, pool, ctx, "RU") // RU now on v2, resolved offline via offlineV2Resolver
	order2 := setupOrder(t, db, pool, ctx, "RU") // RU now on v2, resolved offline via offlineV2Resolver

	resolver := offlineV2Resolver(t)
	executor := successExecutor()
	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, executor)

	count, err := service.chargeWithPricing(ctx, 2)
	require.NoError(t, err)
	assert.Equal(t, 2, count)

	flag1, status1 := readOrderState(t, pool, ctx, order1)
	assert.Equal(t, common.OrderFlagRenewed, flag1)
	assert.Equal(t, common.OrderStatusPaid, status1)

	flag2, status2 := readOrderState(t, pool, ctx, order2)
	assert.Equal(t, common.OrderFlagRenewed, flag2)
	assert.Equal(t, common.OrderStatusPaid, status2)
}

func TestChargeWithPricingIntegration_BothDeclined(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "RU")

	resolver := offlineV2Resolver(t)
	executor := declinedExecutor()
	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, executor)

	count, err := service.chargeWithPricing(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, count)

	flag, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagToRenew, flag, "should not be flagged renewed on decline")
	assert.Equal(t, common.OrderStatusNoSuccess, status)
}

// ---------------------------------------------------------------------------
// RetryPricingErrors — integration tests with real DB
// ---------------------------------------------------------------------------

// flagOrderAsPricingError sets the pricing_error flag directly in the DB.
func flagOrderAsPricingError(t *testing.T, pool *pgxpool.Pool, ctx context.Context, orderID uint) {
	t.Helper()
	_, err := pool.Exec(ctx, `UPDATE orders SET "Flag" = $1 WHERE id = $2`, common.OrderFlagPricingError, orderID)
	require.NoError(t, err)
}

func TestRetryPricingErrorsIntegration_NoPricingErrors(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	// Order has torenew flag, not pricing_error
	setupOrder(t, db, pool, ctx, "US")

	resolver := offlineV2Resolver(t)
	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, successExecutor())

	count, err := service.RetryPricingErrors(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

func TestRetryPricingErrorsIntegration_SuccessfulRetry(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "RU") // RU now on v2, resolved offline via offlineV2Resolver

	// Simulate a previous pricing failure by flagging the order
	flagOrderAsPricingError(t, pool, ctx, orderID)

	resolver := offlineV2Resolver(t)
	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, successExecutor())

	count, err := service.RetryPricingErrors(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	flag, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)
}

func TestRetryPricingErrorsIntegration_StillFailsPricing(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "IL") // IL = v2 → resolver below forces it to fail

	flagOrderAsPricingError(t, pool, ctx, orderID)

	resolver := pricing.NewPriceResolver(
		&failingProfileService{err: errors.New("forced profile error")},
		nil, nil, "",
	)
	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, successExecutor())

	count, err := service.RetryPricingErrors(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, count)

	// Flag should remain pricing_error (re-set by flagPricingError)
	flag, _ := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagPricingError, flag)
}

func TestRetryPricingErrorsIntegration_DeclinedOrderIsUnflagged(t *testing.T) {
	// Regression: before MarkResolvedForRenew, declined orders kept the pricing_error
	// flag because FinalizeRenewal only touches Flag on charge success.
	// After the fix, pricing_error → torenew happens right after resolution, so a
	// subsequent decline leaves the order with torenew, not pricing_error.
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupOrder(t, db, pool, ctx, "RU") // RU now on v2, resolved offline via offlineV2Resolver
	flagOrderAsPricingError(t, pool, ctx, orderID)

	resolver := offlineV2Resolver(t)
	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, declinedExecutor())

	count, err := service.RetryPricingErrors(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, count, "declined orders don't count as charged")

	flag, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagToRenew, flag, "resolved-but-declined order must not keep pricing_error flag")
	assert.Equal(t, common.OrderStatusNoSuccess, status)
}

func TestRetryPricingErrorsIntegration_MixedOrders(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)

	// Order 1: pricing_error, RU → will resolve (v2) and succeed
	order1 := setupOrder(t, db, pool, ctx, "RU")
	flagOrderAsPricingError(t, pool, ctx, order1)

	// Order 2: torenew (normal flow) → NOT picked up by retry
	order2 := setupOrder(t, db, pool, ctx, "RU")

	resolver := offlineV2Resolver(t)
	service := NewBillingService(db, nil, &events.NoopEmitter{}, resolver, successExecutor())

	count, err := service.RetryPricingErrors(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, count, "only the pricing_error order should be retried")

	flag1, _ := readOrderState(t, pool, ctx, order1)
	assert.Equal(t, common.OrderFlagRenewed, flag1, "retried order should be renewed")

	flag2, _ := readOrderState(t, pool, ctx, order2)
	assert.Equal(t, common.OrderFlagToRenew, flag2, "torenew order should not be touched")
}

// ---------------------------------------------------------------------------
// ChargeScheduled — pay-at-course-end first charge, real DB
// ---------------------------------------------------------------------------

// recordingExecutor answers like successExecutor/declinedExecutor and keeps
// each charge request by order ID.
type recordingExecutor struct {
	status string
	mu     sync.Mutex
	reqs   map[uint]*pelecard.ChargeRequest
}

func (r *recordingExecutor) Execute(_ context.Context, req *pelecard.ChargeRequest, _ pelecard.Terminal, orderID uint) (map[string]interface{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reqs == nil {
		r.reqs = map[uint]*pelecard.ChargeRequest{}
	}
	r.reqs[orderID] = req
	return map[string]interface{}{"status": r.status}, nil
}

// setupScheduledOrder creates an account, a saved card, a scheduled order
// charged on chargeOn and the member's redemption of a pct% coupon charging then.
func setupScheduledOrder(t *testing.T, db *repo.OrdersDB, pool *pgxpool.Pool, ctx context.Context, chargeOn time.Time, pct float64) uint {
	t.Helper()
	seq := setupOrderSeq.Add(1)
	kc := fmt.Sprintf("kc-scheduled-%d", seq)
	accountID, err := db.CreateAccount(ctx, repo.Account{
		Email: null.StringFrom(kc + "@example.com"), FirstName: null.StringFrom("Test"), LastName: null.StringFrom("Student"),
		Country: null.StringFrom("RU"), UserKey: null.StringFrom(kc),
	})
	require.NoError(t, err)

	cardID, err := db.CreateCardDetailsAndGetId(ctx, repo.CardDetails{
		AccountID: null.IntFrom(accountID), CCNumber: null.StringFrom("1234"), CCExpDate: null.StringFrom("1230"),
		Token: null.StringFrom("CARD-TOKEN"), Active: null.BoolFrom(true),
	})
	require.NoError(t, err)
	var orderID int
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO orders ("AccountID", "Amount", "Currency", "Type", "ProductType", "Status", starting_date, card_details_id)
		 VALUES ($1, 0, $2, 'recurring', $3, $4, $5, $6) RETURNING id`,
		accountID, common.CurrencyNIS, common.ProductTypeGlobalMembership, common.OrderStatusScheduled, chargeOn, cardID,
	).Scan(&orderID))

	{
		var couponID int
		require.NoError(t, pool.QueryRow(ctx,
			`INSERT INTO coupons (code, type, properties, redeem_until, benefit_months, max_redemptions, charge_on)
			 VALUES ($1, 'percent', $2, $3, 3, 10, $3) RETURNING id`,
			fmt.Sprintf("COURSE-%d", seq), fmt.Sprintf(`{"discount_pct": %g}`, pct), chargeOn).Scan(&couponID))
		_, err = pool.Exec(ctx,
			`INSERT INTO coupon_redemptions (coupon_id, keycloak_id, benefit_start, benefit_end)
			 VALUES ($1, $2, date_trunc('month', $3::timestamptz), date_trunc('month', $3::timestamptz) + interval '3 months')`,
			couponID, kc, chargeOn)
		require.NoError(t, err)
	}
	return uint(orderID)
}

func scheduledService(t *testing.T, db *repo.OrdersDB, executor pelecard.ChargeExecutor) *BillingService {
	resolver := offlineV2Resolver(t)
	resolver.SetCouponProvider(db)
	return NewBillingService(db, nil, &events.NoopEmitter{}, resolver, executor)
}

func TestChargeScheduledIntegration_DueOrdersPaidAtTheirCouponPriceWithSavedCard(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	dueAt := time.Now().Add(-time.Hour)
	half := setupScheduledOrder(t, db, pool, ctx, dueAt, 50)
	quarter := setupScheduledOrder(t, db, pool, ctx, dueAt, 25)
	executor := &recordingExecutor{status: "success"}

	count, err := scheduledService(t, db, executor).ChargeScheduled(ctx, 2)
	require.NoError(t, err)
	assert.Equal(t, 2, count)

	for _, id := range []uint{half, quarter} {
		_, status := readOrderState(t, pool, ctx, id)
		assert.Equal(t, common.OrderStatusPaid, status, "access opens on the charge")
		var paymentDate null.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT "PaymentDate" FROM orders WHERE id=$1`, id).Scan(&paymentDate))
		assert.WithinDuration(t, time.Now(), paymentDate.Time, time.Minute)
		assert.Equal(t, "CARD-TOKEN", executor.reqs[id].Token, "charged with the card saved at registration")
	}
	// Each pays its own coupon price: 50% off is two thirds of 25% off.
	pHalf, pQuarter := executor.reqs[half].Price, executor.reqs[quarter].Price
	require.Positive(t, pQuarter)
	assert.InDelta(t, pQuarter*2/3, pHalf, 1, "the coupon price applies on the charge day")
}

func TestChargeScheduledIntegration_DeclinedStaysScheduledWithoutAccess(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupScheduledOrder(t, db, pool, ctx, time.Now().Add(-time.Hour), 50)

	count, err := scheduledService(t, db, declinedExecutor()).ChargeScheduled(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, count)

	_, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderStatusScheduled, status, "nosuccess would count as a membership; tried again tomorrow")
	member, err := db.HasPaidMembership(ctx, "kc-scheduled-"+fmt.Sprint(setupOrderSeq.Load())+"@example.com")
	require.NoError(t, err)
	assert.False(t, member, "a member who never paid gets no access")
	paymentStatus, success, _ := readPaymentState(t, pool, ctx, orderID)
	assert.Equal(t, common.PaymentStatusFailed, paymentStatus)
	assert.Equal(t, "0", success)

	ids, err := db.GetScheduledOrderIDsDue(ctx)
	require.NoError(t, err)
	assert.Contains(t, ids, orderID, "due again on the next run")
	data, err := db.LoadRenewalData(ctx, orderID)
	require.NoError(t, err, "the retry still finds the saved card")
	assert.Equal(t, "CARD-TOKEN", data.Card.Token.String)
}

// A course coupon that ended after the close step (a run across the 1st) is not
// replaced by the full price, nor by another coupon the member holds: the order
// is left for the next run to close.
func TestChargeScheduledIntegration_CouponEndedMeanwhile_NotCharged(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupScheduledOrder(t, db, pool, ctx, time.Now().Add(-time.Hour), 50)
	_, err := pool.Exec(ctx, `UPDATE coupon_redemptions SET benefit_end = now() - interval '1 second'
		WHERE keycloak_id = (SELECT "UserKey" FROM accounts a JOIN orders o ON o."AccountID" = a.id WHERE o.id = $1)`, orderID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `WITH c AS (INSERT INTO coupons (code, type, properties, redeem_until, benefit_months, max_redemptions)
			VALUES ('PLAIN-ZZZZZ', 'percent', '{"discount_pct": 10}', now() + interval '1 day', 1, 10) RETURNING id)
		INSERT INTO coupon_redemptions (coupon_id, keycloak_id, benefit_start, benefit_end)
		SELECT c.id, a."UserKey", now() - interval '1 day', now() + interval '1 month'
		FROM c, accounts a JOIN orders o ON o."AccountID" = a.id WHERE o.id = $1`, orderID)
	require.NoError(t, err, "a live plain coupon")
	executor := &recordingExecutor{status: "success"}

	count, pricingErrors, err := scheduledService(t, db, executor).chargeOrders(ctx, []uint{orderID}, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
	assert.Equal(t, 1, pricingErrors)
	assert.Empty(t, executor.reqs)
	flag, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderFlagPricingError, flag)
	assert.Equal(t, common.OrderStatusScheduled, status)
}

func TestChargeScheduledIntegration_NotDueUntouched(t *testing.T) {
	db, pool, ctx := newIntegrationDB(t)
	orderID := setupScheduledOrder(t, db, pool, ctx, time.Now().AddDate(0, 0, 1), 50)
	executor := &recordingExecutor{status: "success"}

	count, err := scheduledService(t, db, executor).ChargeScheduled(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
	assert.Empty(t, executor.reqs)

	_, status := readOrderState(t, pool, ctx, orderID)
	assert.Equal(t, common.OrderStatusScheduled, status)
	var payments int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM payments WHERE "OrderID"=$1`, orderID).Scan(&payments))
	assert.Zero(t, payments)
}

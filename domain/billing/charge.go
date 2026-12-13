package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/getsentry/sentry-go"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/domain/pricing"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/pelecard"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/utils"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// resolvedOrder holds pre-resolved data for a single order, ready for charging.
type resolvedOrder struct {
	OrderID uint
	Data    *repo.RenewalData
	Price   *pricing.ChargePrice
}

// credentialStopThreshold is how many orders in a row may fail on the
// credential before the run stops. Every charge uses the same credential, so
// past this point the rest of the run would fail the same way, each order
// leaving a failed payment row and telling the member their payment failed.
// Stopping leaves those orders untouched for a re-run once the credential works.
// Charges that keep ending with no known outcome count the same way: each holds
// its order charge_pending, and an external_payments outage would otherwise hold
// the whole run.
//
// Why 10: above one wave of in-flight orders (RENEWAL_MAX_WORKERS, default 5),
// so one failed token refresh that fails every worker at once does not stop
// the run, yet low enough to cap a real outage at a handful of members.
// Orders already in flight when it trips still finish, so up to
// credentialStopThreshold+maxWorkers-1 orders can fail before the stop. Keep
// --max-workers below 10, or a single wave can trip it.
const credentialStopThreshold = 10

// ErrChargeStoppedOnCredential is returned when the charge phase stopped early
// because orders kept failing on the credential.
var ErrChargeStoppedOnCredential = errors.New("charge stopped: orders keep failing on the credential")

// ErrChargeStoppedOnUnknownOutcome is returned when the charge phase stopped
// early because charges kept getting no clear answer: external_payments or its
// proxy is failing every call. Each such order is held charge_pending, so going
// on would hold the whole run until reconcile-pending releases it.
var ErrChargeStoppedOnUnknownOutcome = errors.New("charge stopped: charges keep ending with no known outcome")

// stopReasonOutcomeUnknown is the stop reason of an order held charge_pending.
const stopReasonOutcomeUnknown = "outcome_unknown"

// runBreaker counts consecutive orders that failed in a way every other order
// would too: on the credential, or with no known outcome. Any other outcome
// resets the count. With several workers, "consecutive" is in completion
// order, which is what matters: a call that works for anyone resets it.
type runBreaker struct {
	consecutive atomic.Int64
	tripped     atomic.Bool
	// tripReason is the stop reason of the order that tripped it. Written
	// once, by that worker; read only after the workers are done.
	tripReason string
}

// record counts one order's outcome: its stop reason, "" when it does not
// count towards stopping.
func (b *runBreaker) record(reason string) {
	if reason == "" {
		b.consecutive.Store(0)
		return
	}
	if b.consecutive.Add(1) >= credentialStopThreshold && b.tripped.CompareAndSwap(false, true) {
		b.tripReason = reason
	}
}

// stopError names why the run stopped.
func (b *runBreaker) stopError() error {
	if b.tripReason == stopReasonOutcomeUnknown {
		return ErrChargeStoppedOnUnknownOutcome
	}
	return ErrChargeStoppedOnCredential
}

// chargeWithPricing runs the two-phase charge process:
// Phase 1 (pre-resolution): load data + resolve pricing for all orders.
// Phase 2 (charge): process resolved orders concurrently with terminal fallback.
func (s *BillingService) chargeWithPricing(ctx context.Context, maxWorkers int) (int, error) {
	orderIDs, err := s.repo.GetOrderIDsToRenew(ctx)
	if err != nil {
		return 0, fmt.Errorf("GetOrderIDsToRenew: %w", err)
	}
	count, _, err := s.chargeOrders(ctx, orderIDs, maxWorkers)
	return count, err
}

// chargeOrders prices and charges the given orders (both phases above); it also
// returns how many failed pricing (flagged pricing_error).
func (s *BillingService) chargeOrders(ctx context.Context, orderIDs []uint, maxWorkers int) (int, int, error) {
	log := utils.LogFor(ctx)
	if len(orderIDs) == 0 {
		log.Info("No orders to renew")
		return 0, 0, nil
	}
	log.Info("Orders collected for renewal", slog.Int("total", len(orderIDs)))

	// Phase 1: Pre-resolve pricing (parallel)
	resolved, pricingErrors := s.preResolve(ctx, orderIDs, maxWorkers)
	log.Info("Pre-resolution complete",
		slog.Int("resolved", len(resolved)),
		slog.Int("pricing_errors", pricingErrors))

	if len(resolved) == 0 {
		log.Warn("All orders failed pricing resolution")
		return 0, pricingErrors, nil
	}

	logDiscountStats(log, resolved)

	// Phase 2: Charge resolved orders concurrently
	count, err := s.chargeResolved(ctx, resolved, maxWorkers)
	return count, pricingErrors, err
}

// preResolve loads renewal data and resolves pricing for all orders concurrently.
// Orders that fail are flagged as pricing_error and excluded from charging.
func (s *BillingService) preResolve(ctx context.Context, orderIDs []uint, maxWorkers int) ([]resolvedOrder, int) {
	log := utils.LogFor(ctx)

	if maxWorkers <= 0 {
		maxWorkers = 1
	}

	type preResolveResult struct {
		order resolvedOrder
		isErr bool
	}

	orderChan := make(chan uint, maxWorkers)
	resultChan := make(chan preResolveResult, len(orderIDs))

	var wg sync.WaitGroup
	for range maxWorkers {
		wg.Go(func() {
			for orderID := range orderChan {
				data, err := s.repo.LoadRenewalData(ctx, orderID)
				if err != nil {
					log.Error("Failed to load renewal data",
						slog.Uint64("order_id", uint64(orderID)),
						slog.Any("err", err))
					s.flagPricingError(ctx, orderID)
					resultChan <- preResolveResult{isErr: true}
					continue
				}

				price, err := s.resolver.Resolve(ctx, data.Account)
				// A pay-later order is only ever charged its coupon price: a coupon that
				// ended since the close step (a run across the 1st) leaves it to be closed.
				if err == nil && data.Order.Status.String == common.OrderStatusScheduled &&
					(price.V2Evaluation == nil || !price.V2Evaluation.HasCourseCoupon(data.Order.StartingDate.Time)) {
					err = errors.New("pay-at-course-end order without its coupon")
				}
				if err != nil {
					log.Error("Failed to resolve pricing",
						slog.Uint64("order_id", uint64(orderID)),
						slog.Int("account_id", data.Account.ID),
						slog.Any("err", err))
					s.flagPricingError(ctx, orderID)
					resultChan <- preResolveResult{isErr: true}
					continue
				}

				resultChan <- preResolveResult{order: resolvedOrder{
					OrderID: orderID,
					Data:    data,
					Price:   price,
				}}
			}
		})
	}

	go func() {
		for _, id := range orderIDs {
			orderChan <- id
		}
		close(orderChan)
	}()

	go func() {
		wg.Wait()
		close(resultChan)
	}()

	var resolved []resolvedOrder
	var pricingErrors int
	for r := range resultChan {
		if r.isErr {
			pricingErrors++
		} else {
			resolved = append(resolved, r.order)
		}
	}

	return resolved, pricingErrors
}

func (s *BillingService) flagPricingError(ctx context.Context, orderID uint) {
	if err := s.repo.FlagOrder(ctx, int(orderID), common.OrderFlagPricingError); err != nil {
		utils.LogFor(ctx).Error("Failed to flag pricing error",
			slog.Uint64("order_id", uint64(orderID)),
			slog.Any("err", err))
	}
}

// chargeResolved processes pre-resolved orders concurrently with terminal fallback (token → emv).
func (s *BillingService) chargeResolved(ctx context.Context, orders []resolvedOrder, maxWorkers int) (int, error) {
	if maxWorkers <= 0 {
		maxWorkers = getDefaultMaxWorkers()
	}

	log := utils.LogFor(ctx)
	log.Info("Starting charge phase", slog.Int("orders", len(orders)), slog.Int("workers", maxWorkers))

	stats := newChargeStats(int64(len(orders)))

	// Not a cancelled context: FinalizeRenewal runs on ctx, and an order already
	// charged must still be finalized.
	var breaker runBreaker
	var processed atomic.Int64

	orderChan := make(chan resolvedOrder, maxWorkers)
	var wg sync.WaitGroup

	for workerID := range maxWorkers {
		wg.Go(func() {
			for ro := range orderChan {
				select {
				case <-ctx.Done():
					log.Info("Context cancelled, worker exiting", slog.Int("worker_id", workerID))
					return
				default:
					// Orders already queued when the breaker tripped are left
					// untouched too.
					if breaker.tripped.Load() {
						continue
					}
					processed.Add(1)
					breaker.record(s.processWithRecovery(ctx, workerID, ro, &stats))
				}
			}
		})
	}

dispatchLoop:
	for _, ro := range orders {
		if breaker.tripped.Load() {
			break
		}
		select {
		case <-ctx.Done():
			log.Info("Context cancelled, stopping dispatch")
			break dispatchLoop
		case orderChan <- ro:
		}
	}
	close(orderChan)
	wg.Wait()

	untouched := int64(len(orders)) - processed.Load()

	successCount := stats.successCount.Get(pelecard.TokenTerminal.Name) + stats.successCount.Get(pelecard.EMVTerminal.Name)
	log.Info("Charge phase completed",
		// --- Overall counts ---
		slog.Int64("total_orders", stats.totalOrders),
		slog.Int64("successful", successCount),
		slog.Int64("via_token", stats.successCount.Get(pelecard.TokenTerminal.Name)),
		slog.Int64("via_emv", stats.successCount.Get(pelecard.EMVTerminal.Name)),
		slog.Float64("success_nis", stats.successSum.Get(common.CurrencyNIS)),
		slog.Float64("success_usd", stats.successSum.Get(common.CurrencyUSD)),
		slog.Float64("success_eur", stats.successSum.Get(common.CurrencyEUR)),
		slog.Int64("declined", stats.failedCount.Get("total")),
		slog.Float64("failed_nis", stats.failedSum.Get(common.CurrencyNIS)),
		slog.Float64("failed_usd", stats.failedSum.Get(common.CurrencyUSD)),
		slog.Float64("failed_eur", stats.failedSum.Get(common.CurrencyEUR)),
		slog.Int64("pre_payment_errors", stats.errorCount.Get("pre_payment")),
		slog.Int64("post_payment_errors", stats.errorCount.Get("post_payment")),
		slog.Int64("charge_success_db_fail", stats.errorCount.Get("charge_success_db_fail")),
		slog.Int64("gateway_errors", stats.errorCount.Get("gateway")),
		slog.Int64("outcome_unknown", stats.errorCount.Get("outcome_unknown")),
		slog.Float64("outcome_unknown_nis", stats.reasonFailedSum.Get("outcome_unknown:"+common.CurrencyNIS)),
		slog.Float64("outcome_unknown_usd", stats.reasonFailedSum.Get("outcome_unknown:"+common.CurrencyUSD)),
		slog.Float64("outcome_unknown_eur", stats.reasonFailedSum.Get("outcome_unknown:"+common.CurrencyEUR)),
		slog.Int64("outcome_unknown_not_held", stats.errorCount.Get("outcome_unknown_not_held")),
		slog.Int64("unauthorized_errors", stats.errorCount.Get("unauthorized")),
		slog.Int64("no_credential_errors", stats.errorCount.Get("no_credential")),
		slog.Float64("no_credential_failed_nis", stats.reasonFailedSum.Get("no_credential:"+common.CurrencyNIS)),
		slog.Float64("no_credential_failed_usd", stats.reasonFailedSum.Get("no_credential:"+common.CurrencyUSD)),
		slog.Float64("no_credential_failed_eur", stats.reasonFailedSum.Get("no_credential:"+common.CurrencyEUR)),
		slog.Float64("unauthorized_failed_nis", stats.reasonFailedSum.Get("unauthorized:"+common.CurrencyNIS)),
		slog.Float64("unauthorized_failed_usd", stats.reasonFailedSum.Get("unauthorized:"+common.CurrencyUSD)),
		slog.Float64("unauthorized_failed_eur", stats.reasonFailedSum.Get("unauthorized:"+common.CurrencyEUR)),
		slog.Int64("panics", stats.errorCount.Get("panic")),
		slog.Int64("untouched_orders", untouched),
		// --- Per pricing version (v2 only; version-tagging is removed in the DB-cleanup step) ---
		slog.Int64("v2_orders", stats.pricingVersionCount.Get("v2")),
		slog.Int64("v2_discounted", stats.v2DiscountCount.Get("eligible")),
		slog.Float64("v2_success_nis", stats.versionSuccessSum.Get("v2:"+common.CurrencyNIS)),
		slog.Float64("v2_success_usd", stats.versionSuccessSum.Get("v2:"+common.CurrencyUSD)),
		slog.Float64("v2_success_eur", stats.versionSuccessSum.Get("v2:"+common.CurrencyEUR)),
		slog.Float64("v2_failed_nis", stats.versionFailedSum.Get("v2:"+common.CurrencyNIS)),
		slog.Float64("v2_failed_usd", stats.versionFailedSum.Get("v2:"+common.CurrencyUSD)),
		slog.Float64("v2_failed_eur", stats.versionFailedSum.Get("v2:"+common.CurrencyEUR)),
		// --- Failure reason breakdown (amounts, cross-version) ---
		slog.Float64("declined_nis", stats.reasonFailedSum.Get("declined:"+common.CurrencyNIS)),
		slog.Float64("declined_usd", stats.reasonFailedSum.Get("declined:"+common.CurrencyUSD)),
		slog.Float64("declined_eur", stats.reasonFailedSum.Get("declined:"+common.CurrencyEUR)),
		slog.Float64("gateway_failed_nis", stats.reasonFailedSum.Get("gateway:"+common.CurrencyNIS)),
		slog.Float64("gateway_failed_usd", stats.reasonFailedSum.Get("gateway:"+common.CurrencyUSD)),
		slog.Float64("gateway_failed_eur", stats.reasonFailedSum.Get("gateway:"+common.CurrencyEUR)),
		slog.Float64("post_payment_failed_nis", stats.reasonFailedSum.Get("post_payment:"+common.CurrencyNIS)),
		slog.Float64("post_payment_failed_usd", stats.reasonFailedSum.Get("post_payment:"+common.CurrencyUSD)),
		slog.Float64("post_payment_failed_eur", stats.reasonFailedSum.Get("post_payment:"+common.CurrencyEUR)))

	if breaker.tripped.Load() {
		// The callers report it to Sentry and the log; reporting it here too gave
		// two events per stop.
		return int(successCount), fmt.Errorf("%w: at least %d orders in a row; %d of %d orders left untouched for a re-run of the same command",
			breaker.stopError(), credentialStopThreshold, untouched, len(orders))
	}

	return int(successCount), nil
}

// processWithRecovery processes a single resolved order with panic recovery and terminal fallback.
// It returns the order's stop reason (see stopReason), which the caller counts
// towards stopping the run.
func (s *BillingService) processWithRecovery(ctx context.Context, workerID int, ro resolvedOrder, stats *chargeStats) (failureReason string) {
	ctx = context.WithValue(ctx, common.CtxLogger, utils.LogFor(ctx).With(
		slog.Int("worker_id", workerID),
		slog.Uint64("order_id", uint64(ro.OrderID))))

	hub := utils.SentryFor(ctx).Clone()
	hub.Scope().SetContext("renewal", sentry.Context{"worker_id": workerID, "order_id": ro.OrderID})
	ctx = sentry.SetHubOnContext(ctx, hub)

	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			utils.LogFor(ctx).Error("Panic in worker",
				slog.Any("panic", r),
				slog.String("stack", stack))
			hub.WithScope(func(scope *sentry.Scope) {
				scope.SetContext("panic", sentry.Context{"stack": stack})
				hub.CaptureException(fmt.Errorf("panic in order renewal: %v", r))
			})
			stats.errorCount.Inc("panic", 1)
		}
	}()

	log := utils.LogFor(ctx)

	// Track pricing version and v2-specific discount stats up front.
	stats.pricingVersionCount.Inc(ro.Price.PricingVersion, 1)
	if ro.Price.PricingVersion == "v2" && ro.Price.V2Evaluation != nil {
		for _, d := range ro.Price.V2Evaluation.Discounts {
			if d.Type == pricing.DiscountTypeDonations {
				if d.Eligible {
					stats.v2DiscountCount.Inc("eligible", 1)
				}
				break
			}
		}
	}

	// === Token Terminal ===
	tokenPayment, tokenErr := processOrder(ctx, s.repo, s.eventEmitter, s.chargeExecutor, ro.Data, ro.Price, pelecard.TokenTerminal)
	if tokenErr == nil {
		if tokenPayment != nil && tokenPayment.Success.String == "1" {
			stats.successCount.Inc(pelecard.TokenTerminal.Name, 1)
			stats.successSum.Inc(ro.Price.Currency, ro.Price.Amount)
			stats.versionSuccessSum.Inc(ro.Price.PricingVersion+":"+ro.Price.Currency, ro.Price.Amount)
			log.Info("Order renewed successfully", slog.String("terminal", pelecard.TokenTerminal.Name))
			return
		}
		// Token declined — fall through to EMV
	} else if handleNonRetryableError(ctx, hub, stats, pelecard.TokenTerminal.Name, ro.Price, tokenPayment, tokenErr) {
		return stopReason(tokenErr)
	} else {
		log.Error("Token terminal gateway error, falling back to EMV", slog.Any("err", tokenErr))
		captureError(hub, pelecard.TokenTerminal.Name, "gateway", tokenErr)
	}

	// === EMV Terminal (fallback) ===
	emvPayment, emvErr := processOrder(ctx, s.repo, s.eventEmitter, s.chargeExecutor, ro.Data, ro.Price, pelecard.EMVTerminal)
	if emvErr == nil {
		if emvPayment != nil && emvPayment.Success.String == "1" {
			stats.successCount.Inc(pelecard.EMVTerminal.Name, 1)
			stats.successSum.Inc(ro.Price.Currency, ro.Price.Amount)
			stats.versionSuccessSum.Inc(ro.Price.PricingVersion+":"+ro.Price.Currency, ro.Price.Amount)
			log.Info("Order renewed successfully", slog.String("terminal", pelecard.EMVTerminal.Name))
			return
		}
		recordDeclinedOrder(ctx, stats, ro.Price)
		return
	}

	if handleNonRetryableError(ctx, hub, stats, pelecard.EMVTerminal.Name, ro.Price, emvPayment, emvErr) {
		return stopReason(emvErr)
	}

	// Gateway error on both terminals
	log.Error("EMV terminal gateway error, all terminals exhausted", slog.Any("err", emvErr))
	captureError(hub, pelecard.EMVTerminal.Name, "gateway", emvErr)
	stats.errorCount.Inc("gateway", 1)
	stats.failedSum.Inc(ro.Price.Currency, ro.Price.Amount)
	stats.versionFailedSum.Inc(ro.Price.PricingVersion+":"+ro.Price.Currency, ro.Price.Amount)
	stats.reasonFailedSum.Inc("gateway:"+ro.Price.Currency, ro.Price.Amount)
	return ""
}

func newChargeStats(totalOrders int64) chargeStats {
	return chargeStats{
		totalOrders:         totalOrders,
		successCount:        utils.NewCounterMap[int64](),
		successSum:          utils.NewCounterMap[float64](),
		failedCount:         utils.NewCounterMap[int64](),
		failedSum:           utils.NewCounterMap[float64](),
		errorCount:          utils.NewCounterMap[int64](),
		pricingVersionCount: utils.NewCounterMap[int64](),
		v2DiscountCount:     utils.NewCounterMap[int64](),
		versionSuccessSum:   utils.NewCounterMap[float64](),
		versionFailedSum:    utils.NewCounterMap[float64](),
		reasonFailedSum:     utils.NewCounterMap[float64](),
	}
}

// chargeStats tracks renewal statistics (thread-safe via CounterMap)
type chargeStats struct {
	totalOrders  int64
	successCount *utils.CounterMap[int64]
	successSum   *utils.CounterMap[float64]
	failedCount  *utils.CounterMap[int64]
	failedSum    *utils.CounterMap[float64]
	errorCount   *utils.CounterMap[int64]

	// Pricing version breakdown
	pricingVersionCount *utils.CounterMap[int64]   // "v1", "v2"
	v2DiscountCount     *utils.CounterMap[int64]   // "eligible"
	versionSuccessSum   *utils.CounterMap[float64] // "v1:NIS", "v2:USD", etc.
	versionFailedSum    *utils.CounterMap[float64] // total not-collected per version+currency
	reasonFailedSum     *utils.CounterMap[float64] // "declined:NIS", "gateway:USD", "post_payment:EUR", etc.
}

func handleNonRetryableError(ctx context.Context, hub *sentry.Hub, stats *chargeStats, terminal string,
	price *pricing.ChargePrice, payment *repo.Payment, err error) bool {
	if errors.Is(err, pelecard.ErrOutcomeUnknown) {
		// It may have been charged: the other terminal could take the money twice.
		recordOutcomeUnknown(ctx, hub, stats, terminal, price, err)
		return true
	}
	if errors.Is(err, common.ErrPrePayment) {
		utils.LogFor(ctx).Error("Pre-payment error",
			slog.String("terminal", terminal),
			slog.Any("err", err))
		captureError(hub, terminal, "pre_payment", err)
		stats.errorCount.Inc("pre_payment", 1)
		return true
	}
	if errors.Is(err, common.ErrPostPayment) {
		recordPostPaymentError(ctx, hub, stats, terminal, payment, err)
		return true
	}
	// Both legs share the credential and the client that fetches it, so falling
	// back cannot help. Non-retryable, so one order costs one failed attempt and
	// one pending payment row rather than four.
	if reason := credentialFailureReason(err); reason != "" {
		utils.LogFor(ctx).Error("credential problem; the other terminal would fail the same way",
			slog.String("terminal", terminal),
			slog.String("reason", reason),
			slog.Any("err", err))
		captureError(hub, terminal, reason, err)
		stats.errorCount.Inc(reason, 1)

		// Still counted in the money totals: without this a run that failed every
		// order on its credential reports failed_nis=0, which reads as a month
		// with nothing to collect.
		stats.failedSum.Inc(price.Currency, price.Amount)
		stats.versionFailedSum.Inc(price.PricingVersion+":"+price.Currency, price.Amount)
		stats.reasonFailedSum.Inc(reason+":"+price.Currency, price.Amount)
		return true
	}
	return false
}

// stopReason names why an order's failure counts towards stopping the run, or
// "" if it does not: a failure every other order would meet too.
func stopReason(err error) string {
	if errors.Is(err, pelecard.ErrOutcomeUnknown) {
		return stopReasonOutcomeUnknown
	}
	return credentialFailureReason(err)
}

// credentialFailureReason names the counter key for an error no terminal can
// recover from, or "" if this is not one. The two are kept apart because a
// rejected credential is a misconfiguration and a missing one is Keycloak being
// unreachable.
func credentialFailureReason(err error) string {
	switch {
	case errors.Is(err, pelecard.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, pelecard.ErrNoCredential):
		return "no_credential"
	default:
		return ""
	}
}

func captureError(hub *sentry.Hub, terminal, errorType string, err error) {
	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("terminal", terminal)
		scope.SetTag("error_type", errorType)
		hub.CaptureException(err)
	})
}

func recordPostPaymentError(ctx context.Context, hub *sentry.Hub, stats *chargeStats, terminal string, payment *repo.Payment, err error) {
	if payment != nil {
		utils.LogFor(ctx).Error("Post-payment error",
			slog.String("terminal", terminal),
			slog.String("payment_status", payment.PaymentStatus.String),
			slog.String("payment_success", payment.Success.String),
			slog.Any("err", err))
		if payment.Success.String == "1" {
			stats.errorCount.Inc("charge_success_db_fail", 1)
		} else {
			stats.failedSum.Inc(payment.Currency.String, payment.Amount.Float64)
			stats.versionFailedSum.Inc(payment.PricingVersion.String+":"+payment.Currency.String, payment.Amount.Float64)
			stats.reasonFailedSum.Inc("post_payment:"+payment.Currency.String, payment.Amount.Float64)
		}
	} else {
		utils.LogFor(ctx).Error("Post-payment error - no payment details",
			slog.String("terminal", terminal),
			slog.Any("err", err))
	}
	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("terminal", terminal)
		scope.SetTag("error_type", "post_payment")
		if payment != nil {
			scope.SetTag("payment_status", payment.PaymentStatus.String)
			scope.SetTag("payment_success", payment.Success.String)
		}
		hub.CaptureException(err)
	})
	stats.errorCount.Inc("post_payment", 1)
}

// recordOutcomeUnknown counts an order held charge_pending. Its amount is
// neither collected nor failed until billing reconcile-pending settles it.
//
// One whose hold could not be written is still torenew, so a re-run of billing
// would charge it again and reconcile-pending never sees it. It gets its own
// Sentry error type, outcome_unknown_not_held, to alert on by itself.
func recordOutcomeUnknown(ctx context.Context, hub *sentry.Hub, stats *chargeStats, terminal string,
	price *pricing.ChargePrice, err error) {
	stats.errorCount.Inc("outcome_unknown", 1)
	stats.reasonFailedSum.Inc("outcome_unknown:"+price.Currency, price.Amount)
	if errors.Is(err, errChargeNotHeld) {
		stats.errorCount.Inc("outcome_unknown_not_held", 1)
		captureError(hub, terminal, "outcome_unknown_not_held", err)
		utils.LogFor(ctx).Error("charge outcome unknown and the order could not be held; "+
			"take it out of torenew by hand before any re-run of billing", slog.String("terminal", terminal))
		return
	}
	captureError(hub, terminal, "outcome_unknown", err)
	utils.LogFor(ctx).Warn("charge outcome unknown; order held for billing reconcile-pending",
		slog.String("terminal", terminal))
}

func recordDeclinedOrder(ctx context.Context, stats *chargeStats, price *pricing.ChargePrice) {
	stats.failedSum.Inc(price.Currency, price.Amount)
	stats.failedCount.Inc("total", 1)
	stats.versionFailedSum.Inc(price.PricingVersion+":"+price.Currency, price.Amount)
	stats.reasonFailedSum.Inc("declined:"+price.Currency, price.Amount)
	utils.LogFor(ctx).Info("Order declined on all terminals")
}

// logDiscountStats logs discount statistics for all resolved orders, grouped by discount type.
// Each log line represents one discount type and shows how much we are giving away vs. the base price.
// Only v2 orders have discount evaluations; v1 orders are skipped.
func logDiscountStats(log *slog.Logger, orders []resolvedOrder) {
	type discountTypeStat struct {
		eligibleOrders   int
		ineligibleOrders int
		amountByCurrency map[string]float64
	}

	byType := make(map[pricing.DiscountType]*discountTypeStat)

	for _, ro := range orders {
		if ro.Price.V2Evaluation == nil {
			continue
		}
		eval := ro.Price.V2Evaluation
		for _, d := range eval.Discounts {
			stat, ok := byType[d.Type]
			if !ok {
				stat = &discountTypeStat{amountByCurrency: make(map[string]float64)}
				byType[d.Type] = stat
			}
			if d.Eligible {
				stat.eligibleOrders++
				stat.amountByCurrency[eval.FinalPrice.Currency] += eval.CountryBase.Amount - eval.FinalPrice.Amount
			} else {
				stat.ineligibleOrders++
			}
		}
	}

	for discountType, stat := range byType {
		log.Info("Pre-charge discount statistics",
			slog.String("discount_type", string(discountType)),
			slog.Int("eligible_orders", stat.eligibleOrders),
			slog.Int("ineligible_orders", stat.ineligibleOrders),
			slog.Float64("discount_nis", stat.amountByCurrency[common.CurrencyNIS]),
			slog.Float64("discount_usd", stat.amountByCurrency[common.CurrencyUSD]),
			slog.Float64("discount_eur", stat.amountByCurrency[common.CurrencyEUR]))
	}
}

func getDefaultMaxWorkers() int {
	if common.Config.RenewalMaxWorkers > 0 {
		return common.Config.RenewalMaxWorkers
	}
	return 5
}

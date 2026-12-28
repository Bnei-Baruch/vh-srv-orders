package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/events"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/pelecard"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// These tests run a renewal charge end to end: the real pelecard.Client talks
// HTTP to a fake external_payments, and the outcome lands in a real database.
// The unit tests around processWithRecovery mock the ChargeExecutor, so they
// never check that what external_payments sends back is read as the error the
// fallback branches on. Here the answer on the wire decides everything.

// gatewayAnswer writes one fake external_payments response.
type gatewayAnswer func(w http.ResponseWriter, r *http.Request)

func answerJSON(code int, body any) gatewayAnswer {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
}

func answerChargeStatus(status string) gatewayAnswer {
	return answerJSON(http.StatusOK, map[string]string{"status": status})
}

func answerSuccess() gatewayAnswer {
	return answerChargeStatus(common.PaymentStatusSuccess)
}

func answerText(code int, body string) gatewayAnswer {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// answerDropConnection closes the connection after reading the request, as a
// proxy or a crashed external_payments would: the charge may have gone through.
func answerDropConnection() gatewayAnswer {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
}

// answerHang never answers: the client's timeout ends the call.
func answerHang() gatewayAnswer {
	return func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}
}

// fakeGateway imitates external_payments' charge routes (one answer per
// terminal) and its charge status route, and records every call.
type fakeGateway struct {
	server *httptest.Server
	token  gatewayAnswer
	emv    gatewayAnswer
	status gatewayAnswer

	// stop releases handlers still answering when the test ends, so closing
	// the server does not wait out a hung answer.
	stop chan struct{}

	mu           sync.Mutex
	charges      []string
	statusLookup []string
}

func newFakeGateway(t *testing.T, token, emv gatewayAnswer) *fakeGateway {
	t.Helper()
	gw := &fakeGateway{token: token, emv: emv, stop: make(chan struct{})}
	gw.server = httptest.NewServer(http.HandlerFunc(gw.serve))
	t.Cleanup(func() {
		close(gw.stop)
		gw.server.Close()
	})
	return gw
}

func (gw *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	gw.mu.Lock()
	var answer gatewayAnswer
	switch {
	case r.URL.Path == "/vh/token/charge":
		gw.charges = append(gw.charges, pelecard.TokenTerminal.Name)
		answer = gw.token
	case r.URL.Path == "/vh/emv/charge":
		gw.charges = append(gw.charges, pelecard.EMVTerminal.Name)
		answer = gw.emv
	case strings.HasPrefix(r.URL.Path, "/vh/charge/"):
		gw.statusLookup = append(gw.statusLookup,
			strings.TrimPrefix(r.URL.Path, "/vh/charge/")+"?"+r.URL.Query().Get("reference"))
		answer = gw.status
	}
	gw.mu.Unlock()

	if answer == nil {
		http.Error(w, "unexpected call "+r.URL.Path, http.StatusTeapot)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-gw.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	answer(w, r.WithContext(ctx))
}

func (gw *fakeGateway) chargeCalls() []string {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	return append([]string(nil), gw.charges...)
}

func (gw *fakeGateway) statusCalls() []string {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	return append([]string(nil), gw.statusLookup...)
}

type staticTokens struct{}

func (staticTokens) Token() (string, error)   { return "test-token", nil }
func (staticTokens) Invalidate()              {}
func (staticTokens) InvalidateToken(_ string) {}

// gatewayClientTimeout stands in for the client's 150s, so a hung gateway
// costs this test a fraction of a second.
const gatewayClientTimeout = 300 * time.Millisecond

func newGatewayClient(baseURL string) *pelecard.Client {
	return &pelecard.Client{
		Client: resty.New().
			SetTimeout(gatewayClientTimeout).
			SetHeader("Content-Type", "application/json"),
		BaseURL: baseURL,
		Tokens:  staticTokens{},
	}
}

// httpChargeExecutor sends every charge through the real pelecard.Client, to
// the per-terminal URL given here instead of the production host the terminal
// carries.
type httpChargeExecutor struct {
	client     *pelecard.Client
	chargeURLs map[string]string
}

func (e *httpChargeExecutor) Execute(ctx context.Context, request *pelecard.ChargeRequest, terminal pelecard.Terminal, _ uint) (map[string]interface{}, error) {
	terminal.ChargeURL = e.chargeURLs[terminal.Name]
	return e.client.ChargeByToken(ctx, request, terminal)
}

type httpChargeRun struct {
	db      *repo.OrdersDB
	pool    *pgxpool.Pool
	ctx     context.Context
	gateway *fakeGateway
	service *BillingService
	orderID uint
	stats   chargeStats
	reason  string
}

// chargeOverHTTP renews one order on the token terminal, falling back to EMV
// the way the billing run does, with tokenURL overriding where the token
// charge goes (empty: the fake gateway).
func chargeOverHTTP(t *testing.T, token, emv gatewayAnswer, tokenURL string) *httpChargeRun {
	t.Helper()
	db, pool, ctx := newIntegrationDB(t)
	gw := newFakeGateway(t, token, emv)
	if tokenURL == "" {
		tokenURL = gw.server.URL + "/vh/token/charge"
	}
	client := newGatewayClient(gw.server.URL)
	executor := &httpChargeExecutor{client: client, chargeURLs: map[string]string{
		pelecard.TokenTerminal.Name: tokenURL,
		pelecard.EMVTerminal.Name:   gw.server.URL + "/vh/emv/charge",
	}}

	run := &httpChargeRun{db: db, pool: pool, ctx: ctx, gateway: gw,
		service: NewBillingService(db, client, &events.NoopEmitter{}, nil, executor),
		orderID: setupOrder(t, db, pool, ctx, "US"), stats: newChargeStats(1)}

	data, err := db.LoadRenewalData(ctx, run.orderID)
	require.NoError(t, err)
	run.reason = run.service.processWithRecovery(ctx, 0,
		resolvedOrder{OrderID: run.orderID, Data: data, Price: testV1Price()}, &run.stats)
	return run
}

// renewalPayments lists the order's payments this run created, oldest first,
// as "status/terminal PMX".
func (run *httpChargeRun) renewalPayments(t *testing.T) []string {
	t.Helper()
	rows, err := run.pool.Query(run.ctx,
		`SELECT COALESCE("PaymentStatus",''), RIGHT(COALESCE("ParamX",''), 1)
		 FROM payments WHERE "OrderID"=$1 AND "ParamX" IS NOT NULL ORDER BY id`, run.orderID)
	require.NoError(t, err)
	defer rows.Close()
	var payments []string
	for rows.Next() {
		var status, pmx string
		require.NoError(t, rows.Scan(&status, &pmx))
		payments = append(payments, status+"/"+pmx)
	}
	require.NoError(t, rows.Err())
	return payments
}

func (run *httpChargeRun) assertHeld(t *testing.T) {
	t.Helper()
	assert.Equal(t, []string{pelecard.TokenTerminal.Name}, run.gateway.chargeCalls(), "no EMV charge after an unknown outcome")
	assert.Equal(t, stopReasonOutcomeUnknown, run.reason)
	assert.Equal(t, int64(1), run.stats.errorCount.Get(stopReasonOutcomeUnknown))
	assert.Equal(t, []string{common.PaymentStatusPending + "/t"}, run.renewalPayments(t))
	flag, _ := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagChargePending, flag)
}

// ---------------------------------------------------------------------------
// Charge: what external_payments answers decides between fallback and hold
// ---------------------------------------------------------------------------

// Every answer that leaves open whether the card was charged holds the
// renewal: payment pending, order out of torenew, and no second charge on EMV.
func TestChargeOverHTTP_UnknownOutcomeIsHeldWithoutEMV(t *testing.T) {
	unknown := map[string]gatewayAnswer{
		"pending":            answerJSON(http.StatusOK, map[string]string{"status": "pending", "error": "left in-process"}),
		"502 from a proxy":   answerText(http.StatusBadGateway, "<html>502 Bad Gateway</html>"),
		"500 after charging": answerJSON(http.StatusInternalServerError, map[string]string{"status": "error"}),
		"unreadable body":    answerText(http.StatusOK, "<html>not json</html>"),
		"dropped connection": answerDropConnection(),
		"no answer in time":  answerHang(),
	}
	for name, answer := range unknown {
		t.Run(name, func(t *testing.T) {
			run := chargeOverHTTP(t, answer, answerSuccess(), "")
			run.assertHeld(t)
		})
	}
}

func TestChargeOverHTTP_SuccessChargesTheTokenTerminalOnly(t *testing.T) {
	run := chargeOverHTTP(t, answerSuccess(), answerSuccess(), "")

	assert.Equal(t, []string{pelecard.TokenTerminal.Name}, run.gateway.chargeCalls())
	assert.Empty(t, run.reason)
	assert.Equal(t, []string{common.PaymentStatusSuccess + "/t"}, run.renewalPayments(t))
	flag, status := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)
}

// A declined card is a known outcome: EMV is tried, and declines too.
func TestChargeOverHTTP_DeclineTriesEMV(t *testing.T) {
	declined := answerChargeStatus("declined")
	run := chargeOverHTTP(t, declined, declined, "")

	assert.Equal(t, []string{pelecard.TokenTerminal.Name, pelecard.EMVTerminal.Name}, run.gateway.chargeCalls())
	assert.Zero(t, run.stats.errorCount.Get(stopReasonOutcomeUnknown))
	assert.Equal(t, []string{common.PaymentStatusFailed + "/t", common.PaymentStatusFailed + "/e"}, run.renewalPayments(t))
	flag, status := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagToRenew, flag)
	assert.Equal(t, common.OrderStatusNoSuccess, status)
}

// A 4xx is refused before any charge, so falling back to EMV cannot charge twice.
func TestChargeOverHTTP_RefusedRequestFallsBackToEMV(t *testing.T) {
	run := chargeOverHTTP(t, answerJSON(http.StatusBadRequest, map[string]string{"status": "error"}), answerSuccess(), "")

	assert.Equal(t, []string{pelecard.TokenTerminal.Name, pelecard.EMVTerminal.Name}, run.gateway.chargeCalls())
	assert.Zero(t, run.stats.errorCount.Get(stopReasonOutcomeUnknown))
	assert.Equal(t, []string{common.PaymentStatusFailed + "/t", common.PaymentStatusSuccess + "/e"}, run.renewalPayments(t))
	flag, _ := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
}

// A token charge that never connected sent nothing, so EMV is safe.
func TestChargeOverHTTP_ConnectionRefusedFallsBackToEMV(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	refusedURL := closed.URL + "/vh/token/charge"
	closed.Close()

	run := chargeOverHTTP(t, nil, answerSuccess(), refusedURL)

	assert.Equal(t, []string{pelecard.EMVTerminal.Name}, run.gateway.chargeCalls())
	assert.Zero(t, run.stats.errorCount.Get(stopReasonOutcomeUnknown))
	assert.Equal(t, []string{common.PaymentStatusFailed + "/t", common.PaymentStatusSuccess + "/e"}, run.renewalPayments(t))
	flag, _ := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
}

// ---------------------------------------------------------------------------
// reconcile-pending: settling a held renewal from external_payments' answer
// ---------------------------------------------------------------------------

// heldOverHTTP holds one renewal, then sets what external_payments will say
// about it when asked.
func heldOverHTTP(t *testing.T, status gatewayAnswer) *httpChargeRun {
	t.Helper()
	run := chargeOverHTTP(t, answerJSON(http.StatusOK, map[string]string{"status": "pending"}), answerSuccess(), "")
	run.assertHeld(t)
	run.gateway.mu.Lock()
	run.gateway.status = status
	run.gateway.mu.Unlock()
	return run
}

func (run *httpChargeRun) reconcile(t *testing.T) ReconcilePendingResult {
	t.Helper()
	result, err := run.service.ReconcilePendingCharges(run.ctx, 0, false)
	require.NoError(t, err)
	require.Equal(t, 1, result.Checked)

	calls := run.gateway.statusCalls()
	require.Len(t, calls, 1)
	assert.True(t, strings.HasPrefix(calls[0], fmt.Sprintf("ord-%d?m-", run.orderID)),
		"asks by the order's user key and the payment's reference, got %q", calls[0])
	return result
}

func TestReconcilePendingOverHTTP_ValidRenewsTheOrder(t *testing.T) {
	run := heldOverHTTP(t, answerChargeStatus("valid"))

	result := run.reconcile(t)

	assert.Equal(t, 1, result.Charged)
	assert.Equal(t, []string{common.PaymentStatusSuccess + "/t"}, run.renewalPayments(t))
	flag, status := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)
}

func TestReconcilePendingOverHTTP_InvalidReturnsTheOrderToTorenew(t *testing.T) {
	run := heldOverHTTP(t, answerChargeStatus("invalid"))

	result := run.reconcile(t)

	assert.Equal(t, 1, result.NotCharged)
	assert.Equal(t, []string{common.PaymentStatusFailed + "/t"}, run.renewalPayments(t))
	flag, _ := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagToRenew, flag)
}

// external_payments' own 404 means it never stored the request, so never charged it.
func TestReconcilePendingOverHTTP_NoSuchRequestReturnsTheOrderToTorenew(t *testing.T) {
	run := heldOverHTTP(t, answerJSON(http.StatusNotFound, map[string]string{"status": "error", "error": "no such request"}))

	result := run.reconcile(t)

	assert.Equal(t, 1, result.NotCharged)
	assert.Equal(t, []string{common.PaymentStatusFailed + "/t"}, run.renewalPayments(t))
	flag, _ := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagToRenew, flag)
}

// A bare 404 (a route that is not there, or a proxy) says nothing about the charge.
func TestReconcilePendingOverHTTP_BareNotFoundKeepsTheHold(t *testing.T) {
	run := heldOverHTTP(t, answerText(http.StatusNotFound, "404 page not found"))

	result := run.reconcile(t)

	assert.Equal(t, 1, result.Errors)
	run.assertHeld(t)
}

func TestReconcilePendingOverHTTP_InProcessKeepsTheHold(t *testing.T) {
	run := heldOverHTTP(t, answerChargeStatus("in-process"))

	result := run.reconcile(t)

	assert.Equal(t, 1, result.Unsettled)
	run.assertHeld(t)
}

// ---------------------------------------------------------------------------
// A rejected credential (#77): the run stops instead of declining every member
// ---------------------------------------------------------------------------

// A 403 is the service's credential being refused, not the member's card: the
// order is not tried on EMV, which shares the credential and would be refused
// the same way, and it counts towards stopping the run.
func TestChargeOverHTTP_ForbiddenSkipsEMV(t *testing.T) {
	run := chargeOverHTTP(t, answerJSON(http.StatusForbidden, map[string]string{"error": "forbidden"}), answerSuccess(), "")

	assert.Equal(t, []string{pelecard.TokenTerminal.Name}, run.gateway.chargeCalls(), "no EMV charge on a refused credential")
	assert.Equal(t, "unauthorized", run.reason)
	assert.Equal(t, int64(1), run.stats.errorCount.Get("unauthorized"))
	assert.Equal(t, []string{common.PaymentStatusFailed + "/t"}, run.renewalPayments(t))
	flag, _ := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagToRenew, flag, "charged again by a re-run once the credential is fixed")
}

// Every charge refused with 403: the run stops after credentialStopThreshold
// orders and leaves the rest untouched for a re-run, instead of booking a
// declined token and EMV payment for every member.
func TestChargeScheduledOverHTTP_ForbiddenStopsTheRun(t *testing.T) {
	const registrations = credentialStopThreshold + 3
	forbidden := answerJSON(http.StatusForbidden, map[string]string{"error": "forbidden"})
	run, orderIDs := scheduledOverHTTP(t, registrations, forbidden, answerSuccess())

	_, err := run.service.ChargeScheduled(run.ctx, 1)

	require.ErrorIs(t, err, ErrChargeStoppedOnCredential)
	calls := run.gateway.chargeCalls()
	assert.Len(t, calls, credentialStopThreshold, "one worker stops at the threshold")
	assert.NotContains(t, calls, pelecard.EMVTerminal.Name)
	var charged, untouched int
	for _, orderID := range orderIDs {
		_, status := readOrderState(t, run.pool, run.ctx, orderID)
		assert.Equal(t, common.OrderStatusScheduled, status, "order %d", orderID)
		if countPayments(t, run, orderID) == 0 {
			untouched++
		} else {
			charged++
		}
	}
	assert.Equal(t, credentialStopThreshold, charged)
	assert.Equal(t, registrations-credentialStopThreshold, untouched)
}

// ---------------------------------------------------------------------------
// Pay at course end (#100): a registration's first charge over HTTP
// ---------------------------------------------------------------------------

// scheduledOverHTTP creates count registrations due an hour ago, each with a
// saved card and a 50% coupon, and a billing service charging them through
// the fake gateway. The returned run's orderID is the first registration.
func scheduledOverHTTP(t *testing.T, count int, token, emv gatewayAnswer) (*httpChargeRun, []uint) {
	t.Helper()
	db, pool, ctx := newIntegrationDB(t)
	gw := newFakeGateway(t, token, emv)
	client := newGatewayClient(gw.server.URL)
	executor := &httpChargeExecutor{client: client, chargeURLs: map[string]string{
		pelecard.TokenTerminal.Name: gw.server.URL + "/vh/token/charge",
		pelecard.EMVTerminal.Name:   gw.server.URL + "/vh/emv/charge",
	}}
	resolver := offlineV2Resolver(t)
	resolver.SetCouponProvider(db)

	orderIDs := make([]uint, count)
	for i := range orderIDs {
		orderIDs[i] = setupScheduledOrder(t, db, pool, ctx, time.Now().Add(-time.Hour), 50)
	}
	return &httpChargeRun{db: db, pool: pool, ctx: ctx, gateway: gw,
		service: NewBillingService(db, client, &events.NoopEmitter{}, resolver, executor),
		orderID: orderIDs[0]}, orderIDs
}

func countPayments(t *testing.T, run *httpChargeRun, orderID uint) int {
	t.Helper()
	var count int
	require.NoError(t, run.pool.QueryRow(run.ctx, `SELECT count(*) FROM payments WHERE "OrderID" = $1`, orderID).Scan(&count))
	return count
}

// chargeScheduled runs one charge-scheduled pass and returns how many
// registrations it charged.
func (run *httpChargeRun) chargeScheduled(t *testing.T) int {
	t.Helper()
	count, err := run.service.ChargeScheduled(run.ctx, 1)
	require.NoError(t, err)
	return count
}

func TestChargeScheduledOverHTTP_SuccessPaysTheRegistration(t *testing.T) {
	run, _ := scheduledOverHTTP(t, 1, answerSuccess(), answerSuccess())

	assert.Equal(t, 1, run.chargeScheduled(t))

	assert.Equal(t, []string{pelecard.TokenTerminal.Name}, run.gateway.chargeCalls())
	assert.Equal(t, []string{common.PaymentStatusSuccess + "/t"}, run.renewalPayments(t))
	flag, status := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)
}

// A declined registration tries EMV like a renewal, then stays scheduled, so
// it opens no access, and is charged again by the next day's run.
func TestChargeScheduledOverHTTP_DeclineStaysScheduledAndIsRetried(t *testing.T) {
	declined := answerChargeStatus("declined")
	run, _ := scheduledOverHTTP(t, 1, declined, declined)

	run.chargeScheduled(t)

	assert.Equal(t, []string{pelecard.TokenTerminal.Name, pelecard.EMVTerminal.Name}, run.gateway.chargeCalls())
	assert.Equal(t, []string{common.PaymentStatusFailed + "/t", common.PaymentStatusFailed + "/e"}, run.renewalPayments(t))
	_, status := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderStatusScheduled, status)

	run.gateway.mu.Lock()
	run.gateway.token = answerSuccess()
	run.gateway.mu.Unlock()
	assert.Equal(t, 1, run.chargeScheduled(t), "retried the next day")
	_, status = readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderStatusPaid, status)
}

// A registration's first charge with no known outcome is held like a renewal:
// no EMV charge, and the next day's run leaves it alone until it is settled.
func TestChargeScheduledOverHTTP_UnknownOutcomeIsHeldAndNotRetried(t *testing.T) {
	run := heldScheduledOverHTTP(t, answerChargeStatus("in-process"))

	assert.Zero(t, run.chargeScheduled(t), "blocked by its unsettled payment")
	assert.Equal(t, []string{pelecard.TokenTerminal.Name}, run.gateway.chargeCalls(), "not charged again")
}

// heldScheduledOverHTTP holds one registration's first charge, then sets what
// external_payments will say about it when asked.
func heldScheduledOverHTTP(t *testing.T, status gatewayAnswer) *httpChargeRun {
	t.Helper()
	run, _ := scheduledOverHTTP(t, 1, answerJSON(http.StatusOK, map[string]string{"status": "pending"}), answerSuccess())
	run.chargeScheduled(t)

	assert.Equal(t, []string{pelecard.TokenTerminal.Name}, run.gateway.chargeCalls(), "no EMV charge after an unknown outcome")
	assert.Equal(t, []string{common.PaymentStatusPending + "/t"}, run.renewalPayments(t))
	flag, orderStatus := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagChargePending, flag)
	assert.Equal(t, common.OrderStatusScheduled, orderStatus)
	run.gateway.mu.Lock()
	run.gateway.status = status
	run.gateway.mu.Unlock()
	return run
}

func TestReconcilePendingOverHTTP_ScheduledValidPaysTheRegistration(t *testing.T) {
	run := heldScheduledOverHTTP(t, answerChargeStatus("valid"))

	result := run.reconcile(t)

	assert.Equal(t, 1, result.Charged)
	assert.Equal(t, []string{common.PaymentStatusSuccess + "/t"}, run.renewalPayments(t))
	flag, status := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)
}

// Settled as not charged, a registration stays scheduled (nosuccess would open
// access) and the next day's run charges it again.
func TestReconcilePendingOverHTTP_ScheduledNotChargedIsRetried(t *testing.T) {
	run := heldScheduledOverHTTP(t, answerChargeStatus("invalid"))

	result := run.reconcile(t)

	assert.Equal(t, 1, result.NotCharged)
	assert.Equal(t, []string{common.PaymentStatusFailed + "/t"}, run.renewalPayments(t))
	_, status := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderStatusScheduled, status)

	run.gateway.mu.Lock()
	run.gateway.token = answerSuccess()
	run.gateway.mu.Unlock()
	assert.Equal(t, 1, run.chargeScheduled(t), "retried the next day")
	flag, status := readOrderState(t, run.pool, run.ctx, run.orderID)
	assert.Equal(t, common.OrderFlagRenewed, flag)
	assert.Equal(t, common.OrderStatusPaid, status)
}

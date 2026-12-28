package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/pelecard"
)

// The fake is only worth running if orders reads each of its answers as the
// outcome it stands for. These tests send charges through the real
// pelecard.Client, so a change on either side that breaks that shows up here.

type staticTokens struct{}

func (staticTokens) Token() (string, error)   { return "test-token", nil }
func (staticTokens) Invalidate()              {}
func (staticTokens) InvalidateToken(_ string) {}

func startFake(t *testing.T, forbidden bool) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	var calls bytes.Buffer
	server := httptest.NewServer(newFake(key, &calls, forbidden))
	t.Cleanup(server.Close)
	return server, &calls
}

func newClient(baseURL string) *pelecard.Client {
	return &pelecard.Client{
		Client:  resty.New().SetTimeout(300*time.Millisecond).SetHeader("Content-Type", "application/json"),
		BaseURL: baseURL,
		Tokens:  staticTokens{},
	}
}

// orderWithCase returns the first order id whose case is c.
func orderWithCase(t *testing.T, c string) int {
	t.Helper()
	for id := 1; id < 100000; id++ {
		if _, got := orderCase(userKey(id)); got == c {
			return id
		}
	}
	t.Fatalf("no order id maps to case %s", c)
	return 0
}

func userKey(orderID int) string {
	return "ord-" + strconv.Itoa(orderID)
}

// charge sends one charge and returns the status orders reads from the answer
// ("success" or anything else, which processOrder books as declined), or the
// error that decides between the EMV fallback and holding the order.
func charge(t *testing.T, server *httptest.Server, orderID int, terminal pelecard.Terminal) (string, error) {
	t.Helper()
	terminal.ChargeURL = server.URL + "/vh/" + terminal.Name + "/charge"
	result, err := newClient(server.URL).ChargeByToken(context.Background(),
		&pelecard.ChargeRequest{UserKey: userKey(orderID), Reference: "m-1t"}, terminal)
	status, _ := result["status"].(string)
	return status, err
}

func TestOrderCase_IsFixedPerOrderAndCoversEveryCase(t *testing.T) {
	seen := map[string]bool{}
	for id := 1; id <= 5000; id++ {
		_, first := orderCase(userKey(id))
		_, second := orderCase(userKey(id))
		require.Equal(t, first, second)
		seen[first] = true
	}
	for _, c := range []string{caseTimeout, casePending, caseHTTP502, caseBadBody, caseDrop, caseHTTP400, caseDecline, caseSuccess} {
		assert.True(t, seen[c], "case %s", c)
	}
}

func TestCharge_UnknownOutcomeCasesReadAsUnknown(t *testing.T) {
	server, _ := startFake(t, false)
	for _, c := range []string{casePending, caseHTTP502, caseBadBody, caseDrop, caseTimeout} {
		t.Run(c, func(t *testing.T) {
			_, err := charge(t, server, orderWithCase(t, c), pelecard.TokenTerminal)
			assert.ErrorIs(t, err, pelecard.ErrOutcomeUnknown)
		})
	}
}

func TestCharge_SuccessReadsAsCharged(t *testing.T) {
	server, _ := startFake(t, false)

	status, err := charge(t, server, orderWithCase(t, caseSuccess), pelecard.TokenTerminal)

	require.NoError(t, err)
	assert.Equal(t, common.PaymentStatusSuccess, status)
}

// A decline is a known outcome: no error, and a status orders books as failed.
func TestCharge_DeclineReadsAsDeclined(t *testing.T) {
	server, _ := startFake(t, false)

	status, err := charge(t, server, orderWithCase(t, caseDecline), pelecard.TokenTerminal)

	require.NoError(t, err)
	assert.NotEqual(t, common.PaymentStatusSuccess, status)
}

// A 400 was refused before any charge: an error, but not an unknown outcome,
// so orders falls back to EMV.
func TestCharge_RefusedRequestIsNotUnknown(t *testing.T) {
	server, _ := startFake(t, false)

	_, err := charge(t, server, orderWithCase(t, caseHTTP400), pelecard.TokenTerminal)

	require.Error(t, err)
	assert.NotErrorIs(t, err, pelecard.ErrOutcomeUnknown)
	assert.NotErrorIs(t, err, pelecard.ErrUnauthorized)
}

// After an unknown outcome the EMV fallback succeeds, so a client that falls
// back shows up as a second charge, and a decline stays a decline.
func TestCharge_EMVSucceedsUnlessDeclined(t *testing.T) {
	server, _ := startFake(t, false)

	status, err := charge(t, server, orderWithCase(t, casePending), pelecard.EMVTerminal)
	require.NoError(t, err)
	assert.Equal(t, common.PaymentStatusSuccess, status)

	status, err = charge(t, server, orderWithCase(t, caseDecline), pelecard.EMVTerminal)
	require.NoError(t, err)
	assert.NotEqual(t, common.PaymentStatusSuccess, status)
}

func TestCharge_ForbiddenReadsAsUnauthorized(t *testing.T) {
	server, _ := startFake(t, true)

	_, err := charge(t, server, orderWithCase(t, caseSuccess), pelecard.TokenTerminal)

	assert.ErrorIs(t, err, pelecard.ErrUnauthorized)
}

func TestChargeStatus_SettlesEachUnknownCase(t *testing.T) {
	server, calls := startFake(t, false)
	client := newClient(server.URL)
	for c, want := range map[string]string{casePending: "valid", caseHTTP502: "invalid", caseBadBody: "in-process"} {
		got, err := client.GetChargeStatus(context.Background(), userKey(orderWithCase(t, c)), "m-1t")
		require.NoError(t, err, c)
		assert.Equal(t, want, got, c)
	}
	assert.Contains(t, calls.String(), `"kind":"status"`)
}

func TestServeHTTP_LogsUnhandledPaths(t *testing.T) {
	server, calls := startFake(t, false)

	resp, err := resty.New().R().Get(server.URL + "/somewhere/else")

	require.NoError(t, err)
	assert.Equal(t, 404, resp.StatusCode())
	assert.Contains(t, calls.String(), `"path":"/somewhere/else"`)
}

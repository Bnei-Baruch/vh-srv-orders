package api

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/aarondl/null/v9"
	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/domain/billing"
	"github.com/Bnei-Baruch/vh-srv-orders/domain/pricing"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/keycloak"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/pelecard"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// The checkout contract is every call this service makes to external_payments
// ("checkout"), as this service's own code makes it: method, path, query, body,
// and the reply keys it reads. It is recorded, not written by hand — each call
// below goes through the real handler or client against a server that only
// records — so it cannot describe a request the code does not send.
//
// external_payments keeps a copy (main/testdata/vh_contract.golden) and replays
// it through its real routes and binder: a renamed, dropped or newly required
// field fails there, in the repository that made the change, rather than in a
// billing run. When this golden changes, copy it over and run that side's
// tests before deploying either service.
//
// Regenerate with:
//
//	go test ./api -run TestCheckoutContract -update-contract
var updateContract = flag.Bool("update-contract", false, "rewrite testdata/checkout_contract.golden")

const checkoutContractPath = "testdata/checkout_contract.golden"

type checkoutContract struct {
	Consumer     string                `json:"consumer"`
	Provider     string                `json:"provider"`
	Interactions []contractInteraction `json:"interactions"`
}

type contractInteraction struct {
	Name   string              `json:"name"`
	Method string              `json:"method"`
	Path   string              `json:"path"`
	Query  map[string][]string `json:"query,omitempty"`
	Body   map[string]any      `json:"body,omitempty"`
	// Reads are the reply keys this service looks at. Empty for a reply it
	// hands on unread.
	Reads []string `json:"reads,omitempty"`
}

type recordedCall struct {
	method, path string
	query        url.Values
	body         map[string]any
}

// recordingCheckout stands in for external_payments: it records each request
// and answers the reply the caller expects for that path, so every caller
// takes its success branch.
func recordingCheckout(t *testing.T) (*httptest.Server, func() []recordedCall) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []recordedCall
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := recordedCall{method: r.Method, path: r.URL.Path, query: r.URL.Query()}
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 0 {
			require.NoError(t, json.Unmarshal(raw, &call.body), "request body to %s is not a JSON object", r.URL.Path)
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/charge"):
			_, _ = io.WriteString(w, `{"status":"success","data":"{}"}`)
		case strings.HasPrefix(r.URL.Path, "/vh/payment/"), r.URL.Path == "/token/muhlafim":
			_, _ = io.WriteString(w, `{}`)
		default:
			_, _ = io.WriteString(w, `{"status":"success","url":"https://pelecard.example/page"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedCall(nil), calls...)
	}
}

func TestCheckoutContract(t *testing.T) {
	// The page handlers append SUFX to ord-N/m-N; a dev shell sets it, and the
	// golden must not depend on that.
	t.Setenv("SUFX", "")
	a := newCheckoutTestApp(t, emptyPriority)
	createCheckoutAccount(t, a, "IL")
	srv, calls := recordingCheckout(t)
	client := &pelecard.Client{Client: resty.New(), BaseURL: srv.URL, Tokens: keycloak.StaticTokenSource("tok")}
	a.ordersAPI.pages = client
	ctx := context.Background()

	var got []contractInteraction
	record := func(name string, reads []string, call func()) {
		before := len(calls())
		call()
		after := calls()
		require.Len(t, after, before+1, "%s: want exactly one call to checkout", name)
		c := after[before]
		got = append(got, contractInteraction{
			Name: name, Method: c.method, Path: c.path,
			Query: c.query, Body: c.body, Reads: reads,
		})
	}

	record("checkout: recurring membership page", nil, func() {
		req := contractCheckout(180, common.CurrencyNIS)
		POST_ROOT(t, a, "/v2/transaction/", req, http.StatusOK)
	})
	record("checkout: one-off payment page", jsonKeys(repo.OrderServiceEmvRes{}), func() {
		req := contractCheckout(1, common.CurrencyUSD)
		req.ProductType = null.StringFrom("ticket")
		req.Type = null.StringFrom("regular")
		POST_ROOT(t, a, "/v2/transaction/", req, http.StatusOK)
	})
	record("member: card update page", nil, func() {
		w := postAs(a, "/v2/transaction/new_token", newTokenBody("new_token_1"))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})
	record("checkout: pay-at-course-end card hold page", nil, func() {
		w := postAs(a, "/v2/transaction/hold_token", newTokenBody("hold_token_1"))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})
	record("admin: card renewal page without CVV", nil, func() {
		body := strings.Replace(newTokenBody("new_token_by_admin_1"), "{", `{"UserKey":"`+USER_KEY+`",`, 1)
		w := postAsRoot(a, "/v2/transaction/new_token_no_cvv", body)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})

	for _, terminal := range []pelecard.Terminal{pelecard.TokenTerminal, pelecard.EMVTerminal} {
		record("billing: renewal charge on the "+terminal.Name+" terminal", []string{"status"}, func() {
			_, err := client.ChargeByToken(ctx, sampleRenewalCharge(terminal), servedBy(srv, terminal))
			require.NoError(t, err)
		})
	}

	record("checkout notify: payment facts", jsonKeys(pelecard.GatewayPayment{}), func() {
		_, err := client.GetPayment(ctx, "ord-7", "m-9")
		require.NoError(t, err)
	})
	record("billing: status of a pending charge", []string{"status"}, func() {
		_, err := client.GetChargeStatus(ctx, "ord-7", "m-9t")
		require.NoError(t, err)
	})
	record("billing: card replacements (muhlafim)", jsonKeys(pelecard.MuhlafimEntry{}), func() {
		_, err := client.FetchMuhlafim(ctx, "01/11/2026 00:00", "30/11/2026 23:59")
		require.NoError(t, err)
	})

	assertContract(t, checkoutContract{
		Consumer: "vh-srv-orders", Provider: "external_payments", Interactions: got,
	})
}

// contractCheckout is a checkout as the site sends it: membershipCheckout with
// the fields it leaves out filled, and a real terminal rather than the dummy.
func contractCheckout(amount float64, currency string) repo.RequestOrder {
	req := membershipCheckout(amount, currency)
	req.TerminalId = null.StringFrom("")
	req.SKU = null.StringFrom(common.ProductSKU40037)
	req.OrderLanguage = null.StringFrom(common.OrderLanguageEnglish)
	req.Organization = null.StringFrom("ben2")
	return req
}

func newTokenBody(reference string) string {
	return `{"FirstName":"Test","LastName":"User","Email":"checkout@example.com",` +
		`"Currency":"USD","Organization":"ben2","OrderLanguage":"EN","Reference":"` + reference + `",` +
		`"SuccessURL":"http://test/success","ErrorURL":"http://test/error","CancelURL":"http://test/cancel"}`
}

// sampleRenewalCharge is the body the renewal run sends, built by the run's own
// BuildChargeRequest.
func sampleRenewalCharge(terminal pelecard.Terminal) *pelecard.ChargeRequest {
	data := &repo.RenewalData{
		Order: &repo.Order{ID: 7, OrderLanguage: null.StringFrom(common.OrderLanguageEnglish)},
		Account: &repo.Account{
			FirstName: null.StringFrom("Test"), LastName: null.StringFrom("User"),
			Email:  null.StringFrom("checkout@example.com"),
			Street: null.StringFrom("1 Main St"), City: null.StringFrom("Tel Aviv"),
		},
	}
	payment := &repo.Payment{
		Ordkey:        null.StringFrom("ord-7"),
		ParamX:        null.StringFrom("m-9" + terminal.PMX),
		AuthNo:        null.StringFrom("0123456"),
		PelecardToken: null.StringFrom("1234567890"),
	}
	price := &pricing.ChargePrice{Amount: 180, Currency: common.CurrencyNIS, PricingVersion: "v2"}
	return billing.BuildChargeRequest(data, price, payment)
}

// servedBy keeps the terminal's real path and moves it onto the recorder.
func servedBy(srv *httptest.Server, terminal pelecard.Terminal) pelecard.Terminal {
	terminal.ChargeURL = srv.URL + strings.TrimPrefix(terminal.ChargeURL, pelecard.EXTERNAL_PAYMENTS_BASE_URL)
	return terminal
}

// jsonKeys lists the keys encoding/json reads into v: what this service takes
// from a reply.
func jsonKeys(v any) []string {
	typ := reflect.TypeOf(v)
	var keys []string
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = typ.Field(i).Name
		}
		keys = append(keys, name)
	}
	sort.Strings(keys)
	return keys
}

func assertContract(t *testing.T, got checkoutContract) {
	t.Helper()
	encoded, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	encoded = append(encoded, '\n')

	if *updateContract {
		require.NoError(t, os.WriteFile(checkoutContractPath, encoded, 0o644))
		return
	}
	want, err := os.ReadFile(checkoutContractPath)
	require.NoError(t, err, "no golden yet: run with -update-contract")
	assert.Equal(t, string(want), string(encoded),
		"a call to external_payments changed. If that is intended, rerun with -update-contract, "+
			"copy %s to external_payments' main/testdata/vh_contract.golden and run its tests there", checkoutContractPath)
}

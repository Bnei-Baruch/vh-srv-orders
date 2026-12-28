package api

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
)

var updateSnapshot = flag.Bool("update", false, "rewrite the router snapshots in testdata/ from the current router")

// The router snapshot pins what the HTTP layer answers before any handler does
// work: which method and path reach which route, what a wrong method, a HEAD,
// a trailing slash or an unknown path get, CORS, and the authentication
// refusal. It exists so the router can be replaced (gin -> net/http) and the
// replacement held to the same answers, line by line.
//
// Routed requests stop at a probe that answers 204 once routing is done, before
// authentication, with the matched pattern in X-Route and the request context
// values set so far in X-Ctx. Every route also goes through the full chain
// without a token, which shows which side of the authentication it is on: 401,
// or its handler's answer for /checkout/notify, the only public route. That
// handler refuses the empty body first, so no database is needed. This file
// knows nothing about the router: it talks to probedHandler and fullHandler,
// which the router's own file provides.
//
// CORS is on only in gin's debug mode, which is also what an empty APP_MODE
// means, so the snapshot is taken in both modes.
//
// A deliberate change is made by running with -update and committing the
// golden diff, which then shows exactly what moved.
func TestRouterSnapshot(t *testing.T) {
	setDefaultLogger(t, slog.NewTextHandler(io.Discard, nil))

	// The public route's answer to an unsigned notice depends on it.
	enforce := common.Config.CheckoutNotifyHMACEnforce
	common.Config.CheckoutNotifyHMACEnforce = false
	t.Cleanup(func() { common.Config.CheckoutNotifyHMACEnforce = enforce })

	for _, mode := range []string{"release", "debug"} {
		t.Run(mode, func(t *testing.T) {
			checkSnapshot(t, "testdata/routes_"+mode+".golden", snapshotLines(t, mode))
		})
	}
}

func snapshotLines(t *testing.T, mode string) []string {
	probed, full := probedHandler(t, mode), fullHandler(t, mode)

	var lines []string
	add := func(h http.Handler, label string, req *http.Request) {
		// Labelled before serving: gin rewrites req.URL.Path when it redirects.
		method, uri := req.Method, req.URL.RequestURI()
		lines = append(lines, describe(label, method, uri, serve(h, req)))
	}

	for _, rc := range snapshotRoutes {
		add(probed, "probe", httptest.NewRequest(rc.method, rc.path, nil))
		add(full, "full", httptest.NewRequest(rc.method, rc.path, nil))
	}

	for _, path := range snapshotPaths() {
		methods := methodsFor(path)
		for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if !slices.Contains(methods, m) {
				add(probed, "probe", httptest.NewRequest(m, path, nil))
			}
		}
		add(probed, "probe", httptest.NewRequest(http.MethodHead, path, nil))
		if strings.HasSuffix(path, "/") {
			// A route registered with a trailing slash: neither the bare path
			// nor anything below it is the same route.
			add(probed, "probe", httptest.NewRequest(methods[0], strings.TrimSuffix(path, "/"), nil))
			add(probed, "probe", httptest.NewRequest(methods[0], path+"x", nil))
		} else {
			add(probed, "probe", httptest.NewRequest(methods[0], path+"/", nil))
		}
		add(probed, "probe", preflight(path))
		add(probed, "cors", withOrigin(httptest.NewRequest(methods[0], path, nil)))
	}

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/", nil),
		httptest.NewRequest(http.MethodGet, "/nope", nil),
		httptest.NewRequest(http.MethodPost, "/nope", nil),
		httptest.NewRequest(http.MethodGet, "/v2", nil),
		httptest.NewRequest(http.MethodGet, "/v2/", nil),
		httptest.NewRequest(http.MethodGet, "/V2/orders", nil),
		httptest.NewRequest(http.MethodGet, "/v2//orders", nil),
		httptest.NewRequest(http.MethodGet, "/v2/orders/../accounts", nil),
		httptest.NewRequest(http.MethodGet, "/v2/order/", nil),
		httptest.NewRequest(http.MethodGet, "/v2/order/7/x", nil),
		httptest.NewRequest(http.MethodGet, "/v2/special/id/", nil),
		httptest.NewRequest(http.MethodGet, "/status/", nil),
		withOrigin(httptest.NewRequest(http.MethodGet, "/nope", nil)),
		preflight("/nope"),
		withHeader(httptest.NewRequest(http.MethodGet, "/v2/orders", nil), "Authorization", "Bearer rejected-token"),
		withHeader(httptest.NewRequest(http.MethodGet, "/v2/orders", nil), "Authorization", "Basic dXNlcjpwYXNz"),
		withHeader(httptest.NewRequest(http.MethodGet, "/v2/orders", nil), "Authorization", "Bearer"),
		withHeader(httptest.NewRequest(http.MethodGet, "/v2/orders", nil), "X-Request-ID", "caller-chosen-id"),
	} {
		add(full, "full", req)
	}
	return lines
}

func checkSnapshot(t *testing.T, golden string, lines []string) {
	t.Helper()
	got := strings.Join(lines, "\n") + "\n"
	if *updateSnapshot {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v — run go test ./api -run TestRouterSnapshot -update to create it", err)
	}
	if got != string(want) {
		t.Errorf("router answers differ from %s:\n%s\nIf the change is deliberate, rerun with -update and commit the golden diff.",
			golden, lineDiff(string(want), got))
	}
}

type routeCase struct {
	method, path string
}

// snapshotRoutes is every route the service serves, with a concrete path for
// the ones that take parameters. The router's own test checks that nothing it
// routes is missing from here.
var snapshotRoutes = []routeCase{
	{"POST", "/checkout/notify"},
	{"GET", "/health"},
	{"GET", "/orders/count/all"},
	{"POST", "/orders/flag"},
	{"POST", "/orders/paid"},
	{"GET", "/payments/activities"},
	{"GET", "/payments/all/a@example.org"},
	{"GET", "/payments/payment/m-1"},
	{"GET", "/status/a@example.org"},
	{"POST", "/v2/account/"},
	{"GET", "/v2/account/7"},
	{"PATCH", "/v2/account/7"},
	{"DELETE", "/v2/account/7"},
	{"DELETE", "/v2/account/7/hard"},
	{"GET", "/v2/account/email/a@example.org"},
	{"POST", "/v2/account/merge"},
	{"GET", "/v2/accounts"},
	{"POST", "/v2/card_detail/"},
	{"GET", "/v2/card_detail/7"},
	{"PATCH", "/v2/card_detail/7"},
	{"DELETE", "/v2/card_detail/7"},
	{"GET", "/v2/card_details"},
	{"GET", "/v2/coupon/"},
	{"POST", "/v2/coupon/"},
	{"PATCH", "/v2/coupon/7"},
	{"DELETE", "/v2/coupon/7/redemption/9"},
	{"POST", "/v2/coupon/7/redemption/9/restore"},
	{"GET", "/v2/coupon/7/redemptions"},
	{"GET", "/v2/coupon/mine"},
	{"POST", "/v2/coupon/redeem"},
	{"DELETE", "/v2/hh_grant/kc-1"},
	{"GET", "/v2/hh_request/"},
	{"POST", "/v2/hh_request/"},
	{"POST", "/v2/hh_request/7/conclude"},
	{"GET", "/v2/manual_discount/"},
	{"POST", "/v2/manual_discount/"},
	{"DELETE", "/v2/manual_discount/kc-1"},
	{"POST", "/v2/operation/"},
	{"POST", "/v2/operation/revert"},
	{"POST", "/v2/order/"},
	{"GET", "/v2/order/7"},
	{"PATCH", "/v2/order/7"},
	{"DELETE", "/v2/order/7"},
	{"POST", "/v2/order/7/cancel-scheduled"},
	{"POST", "/v2/order/offline"},
	{"POST", "/v2/order/update_token"},
	{"GET", "/v2/orders"},
	{"PATCH", "/v2/payment/"},
	{"GET", "/v2/payment/7"},
	{"DELETE", "/v2/payment/7"},
	{"GET", "/v2/payments"},
	{"GET", "/v2/pricing/monthly/kc-1"},
	{"GET", "/v2/special/"},
	{"POST", "/v2/special/"},
	{"DELETE", "/v2/special/7"},
	{"DELETE", "/v2/special/delete/kc-1"},
	{"GET", "/v2/special/email/a@example.org"},
	{"GET", "/v2/special/id/7"},
	{"GET", "/v2/special/keycloak_id/kc-1"},
	{"POST", "/v2/special/update"},
	{"POST", "/v2/transaction/"},
	{"PATCH", "/v2/transaction/"},
	{"GET", "/v2/transaction/7"},
	{"POST", "/v2/transaction/hold_token"},
	{"POST", "/v2/transaction/new_token"},
	{"POST", "/v2/transaction/new_token_no_cvv"},
	{"POST", "/v2/transaction/scheduled"},
}

// snapshotPaths is each distinct path in snapshotRoutes, in first-seen order.
func snapshotPaths() []string {
	var paths []string
	for _, rc := range snapshotRoutes {
		if !slices.Contains(paths, rc.path) {
			paths = append(paths, rc.path)
		}
	}
	return paths
}

func methodsFor(path string) []string {
	var methods []string
	for _, rc := range snapshotRoutes {
		if rc.path == path {
			methods = append(methods, rc.method)
		}
	}
	return methods
}

// contextValues names the values the middleware has put in a request's context,
// which handlers read and a replaced chain has to set as well.
func contextValues(ctx context.Context) string {
	var set []string
	for _, key := range []string{common.CtxRequestID, common.CtxLogger, common.CtxEventBuilder,
		common.CtxTokenSource, common.CtxAuthClaims} {
		if ctx.Value(key) != nil {
			set = append(set, key)
		}
	}
	return strings.Join(set, " ")
}

const snapshotOrigin = "https://example.org"

func withOrigin(req *http.Request) *http.Request {
	return withHeader(req, "Origin", snapshotOrigin)
}

func withHeader(req *http.Request, key, value string) *http.Request {
	req.Header.Set(key, value)
	return req
}

func preflight(path string) *http.Request {
	req := withOrigin(httptest.NewRequest(http.MethodOptions, path, nil))
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	return req
}

func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// recordedHeaders are the response headers a client or a browser acts on.
// X-Request-ID is generated per request, so only whether it was echoed is
// recorded; Date and Last-Modified vary run to run.
var recordedHeaders = []string{
	"X-Route", "X-Ctx", "Allow", "Location", "Content-Type", "Content-Length",
	"X-Content-Type-Options", "WWW-Authenticate", "Vary",
	"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials",
	"Access-Control-Allow-Methods", "Access-Control-Allow-Headers",
	"Access-Control-Expose-Headers", "Access-Control-Max-Age",
}

func describe(label, method, uri string, w *httptest.ResponseRecorder) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-5s %-7s %-45s -> %d", label, method, uri, w.Code)

	h := w.Header()
	for _, name := range recordedHeaders {
		if v := h.Values(name); len(v) > 0 {
			fmt.Fprintf(&b, " | %s: %s", name, strings.Join(v, ", "))
		}
	}
	switch rid := h.Get("X-Request-ID"); {
	case rid == "":
		b.WriteString(" | no-request-id")
	case rid == "caller-chosen-id":
		b.WriteString(" | request-id: echoed")
	default:
		b.WriteString(" | request-id: generated")
	}

	body := strings.TrimSpace(w.Body.String())
	body = strings.ReplaceAll(body, "\n", `\n`)
	if len(body) > 80 {
		body = body[:80] + "…"
	}
	if body != "" {
		fmt.Fprintf(&b, " | body: %s", body)
	}
	return b.String()
}

// lineDiff lists the lines only in want (-) and only in got (+), in order.
func lineDiff(want, got string) string {
	wantLines, gotLines := strings.Split(want, "\n"), strings.Split(got, "\n")
	var b strings.Builder
	for _, l := range wantLines {
		if !slices.Contains(gotLines, l) {
			b.WriteString("- " + l + "\n")
		}
	}
	for _, l := range gotLines {
		if !slices.Contains(wantLines, l) {
			b.WriteString("+ " + l + "\n")
		}
	}
	return b.String()
}

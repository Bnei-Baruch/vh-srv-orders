package api

import (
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
)

var updateSnapshot = flag.Bool("update", false, "rewrite the router snapshots in testdata/ from the current router")

// The router snapshot pins what the HTTP layer answers before any handler does
// work: which method and path reach which route, what a wrong method, a HEAD,
// a trailing slash or an unknown path get, CORS, and the authentication
// refusal. It exists so the router can be replaced (gin -> net/http) and the
// replacement held to the same answers, line by line.
//
// No handler runs, so no database is needed. Routed requests stop at a probe
// that answers 204 with the matched pattern in X-Route once routing is done,
// before authentication; only requests that are refused before a handler (no
// token, a rejected token, no route) go through the full chain. This file
// knows nothing about the router: it talks to probedHandler and fullHandler,
// which the router's own file provides.
//
// CORS is on only in gin's debug mode, which is also what an empty APP_MODE
// means, so the snapshot is taken in both modes.
//
// A deliberate change is made by running with -update and committing the
// golden diff, which then shows exactly what moved.
func TestRouterSnapshot(t *testing.T) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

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
		if rc.guard == guardAuth {
			add(full, "full", httptest.NewRequest(rc.method, rc.path, nil))
		}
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

type guard int

const (
	guardNone guard = iota // public: reaches its handler, so probed only
	guardAuth              // behind middleware.Authentication
)

type routeCase struct {
	method, path string
	guard        guard
}

// snapshotRoutes is every route the service serves, with a concrete path for
// the ones that take parameters. The router's own test checks that nothing it
// routes is missing from here.
var snapshotRoutes = []routeCase{
	{"POST", "/checkout/notify", guardNone},
	{"GET", "/health", guardAuth},
	{"GET", "/orders/count/all", guardAuth},
	{"POST", "/orders/flag", guardAuth},
	{"POST", "/orders/paid", guardAuth},
	{"GET", "/payments/activities", guardAuth},
	{"GET", "/payments/all/a@example.org", guardAuth},
	{"GET", "/payments/payment/m-1", guardAuth},
	{"GET", "/status/a@example.org", guardAuth},
	{"POST", "/v2/account/", guardAuth},
	{"GET", "/v2/account/7", guardAuth},
	{"PATCH", "/v2/account/7", guardAuth},
	{"DELETE", "/v2/account/7", guardAuth},
	{"DELETE", "/v2/account/7/hard", guardAuth},
	{"GET", "/v2/account/email/a@example.org", guardAuth},
	{"POST", "/v2/account/merge", guardAuth},
	{"GET", "/v2/accounts", guardAuth},
	{"POST", "/v2/card_detail/", guardAuth},
	{"GET", "/v2/card_detail/7", guardAuth},
	{"PATCH", "/v2/card_detail/7", guardAuth},
	{"DELETE", "/v2/card_detail/7", guardAuth},
	{"GET", "/v2/card_details", guardAuth},
	{"GET", "/v2/coupon/", guardAuth},
	{"POST", "/v2/coupon/", guardAuth},
	{"PATCH", "/v2/coupon/7", guardAuth},
	{"DELETE", "/v2/coupon/7/redemption/9", guardAuth},
	{"GET", "/v2/coupon/7/redemptions", guardAuth},
	{"GET", "/v2/coupon/mine", guardAuth},
	{"POST", "/v2/coupon/redeem", guardAuth},
	{"DELETE", "/v2/hh_grant/kc-1", guardAuth},
	{"GET", "/v2/hh_request/", guardAuth},
	{"POST", "/v2/hh_request/", guardAuth},
	{"POST", "/v2/hh_request/7/conclude", guardAuth},
	{"GET", "/v2/manual_discount/", guardAuth},
	{"POST", "/v2/manual_discount/", guardAuth},
	{"DELETE", "/v2/manual_discount/kc-1", guardAuth},
	{"POST", "/v2/operation/", guardAuth},
	{"POST", "/v2/operation/revert", guardAuth},
	{"POST", "/v2/order/", guardAuth},
	{"GET", "/v2/order/7", guardAuth},
	{"PATCH", "/v2/order/7", guardAuth},
	{"DELETE", "/v2/order/7", guardAuth},
	{"POST", "/v2/order/7/cancel-scheduled", guardAuth},
	{"POST", "/v2/order/offline", guardAuth},
	{"POST", "/v2/order/update_token", guardAuth},
	{"GET", "/v2/orders", guardAuth},
	{"PATCH", "/v2/payment/", guardAuth},
	{"GET", "/v2/payment/7", guardAuth},
	{"DELETE", "/v2/payment/7", guardAuth},
	{"GET", "/v2/payments", guardAuth},
	{"GET", "/v2/pricing/monthly/kc-1", guardAuth},
	{"GET", "/v2/special/", guardAuth},
	{"POST", "/v2/special/", guardAuth},
	{"DELETE", "/v2/special/7", guardAuth},
	{"DELETE", "/v2/special/delete/kc-1", guardAuth},
	{"GET", "/v2/special/email/a@example.org", guardAuth},
	{"GET", "/v2/special/id/7", guardAuth},
	{"GET", "/v2/special/keycloak_id/kc-1", guardAuth},
	{"POST", "/v2/special/update", guardAuth},
	{"POST", "/v2/transaction/", guardAuth},
	{"PATCH", "/v2/transaction/", guardAuth},
	{"GET", "/v2/transaction/7", guardAuth},
	{"POST", "/v2/transaction/hold_token", guardAuth},
	{"POST", "/v2/transaction/new_token", guardAuth},
	{"POST", "/v2/transaction/new_token_no_cvv", guardAuth},
	{"POST", "/v2/transaction/scheduled", guardAuth},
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
	"X-Route", "Allow", "Location", "Content-Type", "Content-Length",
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

package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gin-gonic/gin"

	"github.com/Bnei-Baruch/vh-srv-orders/api/middleware"
)

// The gin side of the router snapshot. Replacing the router replaces this file
// and nothing in routes_snapshot_test.go or the golden files.

// rejectingVerifier refuses every token, so the full chain shows the refusal
// without reaching Keycloak.
type rejectingVerifier struct{}

func (rejectingVerifier) Verify(context.Context, string) (*oidc.IDToken, error) {
	return nil, errors.New("snapshot: token rejected")
}

// probedHandler is the production chain with a probe after the global
// middleware: a routed request stops there with 204, the matched pattern in
// X-Route and the context values set in X-Ctx, before authentication and the
// handler.
func probedHandler(t *testing.T, mode string) http.Handler {
	t.Helper()
	a := newSnapshotApp(mode)
	a.gEngine.Use(func(c *gin.Context) {
		if path := c.FullPath(); path != "" {
			c.Header("X-Route", c.Request.Method+" "+muxPattern(path))
			c.Header("X-Ctx", contextValues(c.Request.Context()))
			c.AbortWithStatus(http.StatusNoContent)
		}
	})
	a.initRoutes(middleware.Authentication(rejectingVerifier{}))
	a.initHealth()
	return a.gEngine
}

// fullHandler is the production chain, unchanged.
func fullHandler(t *testing.T, mode string) http.Handler {
	t.Helper()
	a := newSnapshotApp(mode)
	a.initRoutes(middleware.Authentication(rejectingVerifier{}))
	a.initHealth()
	return a.gEngine
}

func newSnapshotApp(mode string) *App {
	gin.SetMode(mode)
	gin.DefaultWriter = io.Discard // debug mode lists every route as it is added
	a := NewApp()
	a.gEngine = gin.New()
	a.useMiddleware()
	return a
}

// muxPattern writes a gin path in net/http's pattern syntax, so the golden
// files read the same whichever router produced them: :name -> {name}, and a
// trailing slash -> {$}, which is how ServeMux spells "exactly this path".
func muxPattern(path string) string {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		if strings.HasPrefix(s, ":") {
			segments[i] = "{" + s[1:] + "}"
		}
	}
	p := strings.Join(segments, "/")
	if strings.HasSuffix(p, "/") {
		p += "{$}"
	}
	return p
}

// Every route gin serves has a case in snapshotRoutes, so a route added later
// cannot be left out of the snapshot unnoticed.
func TestRouterSnapshotCoversEveryRoute(t *testing.T) {
	probed := probedHandler(t, gin.ReleaseMode)
	covered := map[string]bool{}
	for _, rc := range snapshotRoutes {
		w := httptest.NewRecorder()
		probed.ServeHTTP(w, httptest.NewRequest(rc.method, rc.path, nil))
		covered[w.Header().Get("X-Route")] = true
	}

	gin.SetMode(gin.ReleaseMode)
	a := NewApp()
	a.gEngine = gin.New()
	a.initRoutes()
	a.initHealth()
	for _, route := range a.gEngine.Routes() {
		if key := route.Method + " " + muxPattern(route.Path); !covered[key] {
			t.Errorf("%s has no case in snapshotRoutes", key)
		}
	}
}

package api

import (
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
)

// The gin side of the error-path golden: the production global middleware in
// release mode, and the handlers each scenario reaches.

func errorPathHandler(t *testing.T) http.Handler {
	t.Helper()
	gin.SetMode(gin.ReleaseMode)
	gin.DefaultWriter = io.Discard
	gin.DefaultErrorWriter = io.Discard // Recovery's stack dump
	a := NewApp()
	a.gEngine = gin.New()
	a.useMiddleware()
	r := a.gEngine

	r.GET("/ep/ok", func(c *gin.Context) { c.JSON(epOK, gin.H{"success": true}) })
	r.GET("/ep/not-found", func(c *gin.Context) { c.Status(http.StatusNotFound) })
	r.POST("/ep/bad-request-error", func(c *gin.Context) {
		_ = c.Error(errEP)
		c.JSON(http.StatusBadRequest, gin.H{"error": "bad"})
	})
	r.GET("/ep/fail-one", func(c *gin.Context) {
		c.Status(epServerError)
		_ = c.Error(errEP)
	})
	r.GET("/ep/fail-two", func(c *gin.Context) {
		c.Status(epServerError)
		_ = c.Error(errEP)
		_ = c.Error(errors.New("ep: second failure"))
	})
	r.GET("/ep/fail-bare", func(c *gin.Context) { c.Status(epServerError) })
	r.GET("/ep/fail-after-body", func(c *gin.Context) {
		c.JSON(epServerError, gin.H{"error": "x"})
		_ = c.Error(errEP)
	})
	r.GET("/ep/abort-with-error", func(c *gin.Context) {
		_ = c.AbortWithError(epServerError, errEP)
	})
	r.GET("/ep/panic-string", func(c *gin.Context) { panic("ep: boom") })
	r.GET("/ep/panic-error", func(c *gin.Context) { panic(errEP) })
	r.GET("/ep/panic-int", func(c *gin.Context) { panic(42) })
	r.GET("/ep/panic-after-body", func(c *gin.Context) {
		c.JSON(epOK, gin.H{"partial": true})
		panic("ep: late boom")
	})
	r.GET("/ep/params/:id/:keycloak_id", func(c *gin.Context) { c.Status(epOK) })
	return r
}

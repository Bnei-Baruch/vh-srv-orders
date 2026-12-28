package api

import (
	"net/http"
	"testing"
	"time"
)

// The server is bounded on every side but the one left open on purpose; see
// newServer for why each value is what it is.
func TestNewServer_IsBounded(t *testing.T) {
	s := newServer(":0", http.NotFoundHandler())
	for name, got := range map[string]time.Duration{
		"ReadHeaderTimeout": s.ReadHeaderTimeout,
		"ReadTimeout":       s.ReadTimeout,
		"IdleTimeout":       s.IdleTimeout,
	} {
		if got <= 0 {
			t.Errorf("%s is %v: a client could hold the connection open indefinitely", name, got)
		}
	}
	if s.ReadHeaderTimeout > 30*time.Second {
		t.Errorf("ReadHeaderTimeout %v: headers are small; a long allowance is what a slow-header attack needs", s.ReadHeaderTimeout)
	}
	if want := 2 * time.Minute; s.WriteTimeout != want {
		t.Errorf("WriteTimeout = %v, want %v (see newServer)", s.WriteTimeout, want)
	}
	if s.MaxHeaderBytes != 1<<20 {
		t.Errorf("MaxHeaderBytes = %d", s.MaxHeaderBytes)
	}
}

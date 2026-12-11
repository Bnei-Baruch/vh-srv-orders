package api

import (
	"net/http"
	"time"
)

// newServer replaces gin's Run, which builds an http.Server with every timeout
// at zero: a client can open a connection, dribble its headers or body, and
// hold a goroutine and a file descriptor for as long as it likes, without ever
// completing a request.
//
// ReadHeaderTimeout is what stops that; it is short because headers are small.
//
// ReadTimeout covers the whole request, body included. Two minutes, because
// PATCH /v2/payment/ takes a receipt upload of up to 32 MB (ParseMultipartForm
// in payments_handlers.go): that is about 2 Mbit/s, slower than any admin
// connection we expect.
//
// WriteTimeout covers handler execution plus writing the response. Two
// minutes. The slowest handlers are the payment page call, bounded at 30s
// (pelecard.pageRequestTimeout), and the monthly price, which makes a few
// Priority requests of up to 30s each and calls the accounting service and
// vh-srv-profile. Those last two clients set no timeout of their own, so this
// is also what bounds a request stuck waiting on either.
//
// IdleTimeout closes keep-alive connections nobody is using.
func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

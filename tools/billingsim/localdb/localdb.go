// Package localdb guards the billing simulation tools against a production
// database: every tool that opens a connection checks the URL here first.
package localdb

import (
	"fmt"
	"net/url"
)

var localHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

// RequireLocal returns an error unless dbURL is a postgres URL whose host is
// this machine. A simulation writes payments and order states, so it must
// never reach a shared database, whatever credentials are in the URL.
func RequireLocal(dbURL string) error {
	parsed, err := url.Parse(dbURL)
	if err != nil {
		return fmt.Errorf("localdb.RequireLocal: %w", err)
	}
	if parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		return fmt.Errorf("localdb.RequireLocal: want a postgres:// URL, got scheme %q", parsed.Scheme)
	}
	if !localHosts[parsed.Hostname()] {
		return fmt.Errorf("localdb.RequireLocal: refusing host %q: simulations run on a local copy only", parsed.Hostname())
	}
	if host := parsed.Query().Get("host"); host != "" && !localHosts[host] {
		return fmt.Errorf("localdb.RequireLocal: refusing host parameter %q: simulations run on a local copy only", host)
	}
	return nil
}

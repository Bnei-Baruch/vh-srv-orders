package utils

import (
	"errors"
	"fmt"

	"github.com/go-resty/resty/v2"
)

// APIError is the {"error": "..."} body our own services (accounting,
// profile) answer with on failure. Clients register it with resty's
// SetError so RespError can read it.
type APIError struct {
	Error string `json:"error"`
}

// RespError returns nil unless resty counts the response as an error
// (status >= 400). For an error it returns the service's own message from an
// APIError body, or, when the body has none (not JSON, or JSON without
// "error"), the status and raw body.
func RespError(resp *resty.Response) error {
	if !resp.IsError() {
		return nil
	}
	if apiErr, ok := resp.Error().(*APIError); ok && apiErr.Error != "" {
		return errors.New(apiErr.Error)
	}
	return fmt.Errorf("unexpected response: [%s] %s", resp.Status(), resp.String())
}

// RespStatusError is RespError for outside APIs (Priority, Pelecard) whose
// error body isn't our APIError: nil unless the status is >= 400, otherwise
// "<what> [<status>]: <body>".
func RespStatusError(resp *resty.Response, what string) error {
	if !resp.IsError() {
		return nil
	}
	return fmt.Errorf("%s [%d]: %s", what, resp.StatusCode(), resp.String())
}

// Package logtext formats values for the shared packages' debug logs, so that
// they read the same everywhere.
package logtext

import (
	"net/http"
	"strconv"
	"time"

	"github.com/ionos-cloud/sdk-go-bundle/shared/errclass"
)

// Wait rounds d for the log.
func Wait(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(100 * time.Millisecond)
	}
	return d.Round(time.Millisecond)
}

// Failure formats a failure for the log, e.g. "409 VDC-5-110 (ShortRetry)",
// or "FAILED VDC-5-601 (BackoffThenStop)" for an asynchronous request that
// failed (status below 400: the status of the poll that reported it).
func Failure(status int, code string, class errclass.Class) string {
	s := strconv.Itoa(status)
	if status < http.StatusBadRequest {
		s = "FAILED"
	}
	if code != "" {
		s += " " + code
	}
	return s + " (" + class.String() + ")"
}

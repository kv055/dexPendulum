package cex

import (
	"errors"
	"testing"
)

func TestRefusedNeedsAClearReason(t *testing.T) {
	for reason, want := range map[string]bool{
		"insufficient balance":              true,
		"Duplicate order sent.":             false,
		"clientOrderIdAlreadyExist":         false,
		"EOrder:Unknown order":              false,
		"UNKNOWN_FAILURE_REASON":            false,
		"withdrawal amount below the limit": true,
	} {
		if got := errors.Is(Refused(errors.New(reason)), ErrRefused); got != want {
			t.Errorf("%q: refused=%t, want %t", reason, got, want)
		}
	}
	for status, want := range map[int]bool{200: false, 400: true, 403: true, 408: false, 409: false, 429: true, 500: false, 503: false} {
		if got := RefusedStatus(status); got != want {
			t.Errorf("HTTP %d: refused=%t, want %t", status, got, want)
		}
	}
}

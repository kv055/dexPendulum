package cex

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// An order or withdrawal that fails has an unknown result unless its error
// carries one of these two. docs/exchange-rules.md lists the proof per exchange.
var (
	// ErrNotSent proves that the request never left, for example because a check
	// before it failed. It is safe to send it later.
	ErrNotSent = errors.New("nothing was sent to the exchange")
	// ErrRefused proves that the exchange turned the request down.
	ErrRefused = errors.New("refused by the exchange")
	// ErrBelowMinimum means that the order is smaller than the exchange accepts.
	ErrBelowMinimum = errors.New("below the smallest order")
)

// NotSent marks a failure that happened before the request was sent.
func NotSent(err error) error { return fmt.Errorf("%w: %w", ErrNotSent, err) }

// Refused marks a reply that the exchange documents as a refusal. A reason that
// names an unknown error or an ID used before proves nothing, so it stays unmarked.
func Refused(err error) error {
	reason := strings.ToLower(err.Error())
	if strings.Contains(reason, "duplicate") || strings.Contains(reason, "alreadyexist") || strings.Contains(reason, "unknown") {
		return err
	}
	return fmt.Errorf("%w: %w", ErrRefused, err)
}

// RefusedStatus reports whether an HTTP status is a refusal. After 408 and 409 the
// request may still have been carried out.
func RefusedStatus(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusConflict
}

// Package releaseerr classifies BTC release failures by what the venue can have
// received. A failure without one of these marks is ambiguous: the release may
// have gone through, so it must never be submitted again automatically.
package releaseerr

import (
	"errors"
	"fmt"
)

var (
	// NotSent marks a failure from before the venue's irreversible release
	// call. Trying again cannot release twice.
	NotSent = errors.New("no release was sent")
	// Refused is a NotSent failure caused by the trade itself, such as a
	// dispute. Trying again does not help; an operator has to decide.
	Refused = fmt.Errorf("release refused, %w", NotSent)
)

// MarkNotSent adds NotSent to err. Use it only where the release call provably
// has not been made.
func MarkNotSent(err error) error {
	if err == nil || errors.Is(err, NotSent) {
		return err
	}
	return fmt.Errorf("%w: %w", NotSent, err)
}

// Refusef builds a Refused error.
func Refusef(format string, args ...any) error {
	return fmt.Errorf("%w: %w", Refused, fmt.Errorf(format, args...))
}

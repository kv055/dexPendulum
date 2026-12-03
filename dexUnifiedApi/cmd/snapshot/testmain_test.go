package main

import (
	"os"
	"testing"
)

// TestMain turns off the retry waits meant for remote venues, so tests with
// failing fake venues do not sleep. Tests of the waits set them themselves.
func TestMain(m *testing.M) {
	robosatsRetryDelay = 0
	peachRetryDelay = 0
	os.Exit(m.Run())
}

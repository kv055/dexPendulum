package accounthealth

import (
	"sync"
	"testing"
)

func TestConcurrentBisqAccountMessages(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); newBisqAccountMessage("GetPaymentAccountsRequest") }()
	}
	wg.Wait()
}

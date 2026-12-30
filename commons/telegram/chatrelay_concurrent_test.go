package telegram

import (
	"context"
	"sync"
	"testing"
)

type concurrentChat struct{ n int }

func (c *concurrentChat) SendMessage(context.Context, string, string) error   { return nil }
func (c *concurrentChat) Messages(context.Context, string) ([]Message, error) { return nil, nil }
func TestPollDuringChatReplacement(t *testing.T) {
	r := NewChatRelay(nil, nil)
	r.Register("ex", "a", &concurrentChat{})
	ac := r.snapshot()[0]
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			r.Register("ex", "a", &concurrentChat{i})
		}
	}()
	for i := 0; i < 100; i++ {
		r.pollChat(context.Background(), ac)
	}
	wg.Wait()
}

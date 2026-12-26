package mostro

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nbd-wtf/go-nostr"
)

// Transport establishes the response subscription before exposing Publish.
// Every operation owns its connections and must close them, including on timeout.
type Transport interface {
	Open(context.Context, nostr.Filter) (Connection, error)
	Query(context.Context, nostr.Filter) ([]nostr.Event, error)
}
type Connection interface {
	Events() <-chan nostr.Event
	// History contains the complete replay received before EOSE on every relay.
	History() []nostr.Event
	Publish(context.Context, nostr.Event) error
	Close()
}
type RelayTransport struct{ Relays []string }
type relayConnection struct {
	cancel  context.CancelFunc
	relays  []*nostr.Relay
	history []nostr.Event
	events  chan nostr.Event
	wg      sync.WaitGroup
	once    sync.Once
}

func (c *relayConnection) History() []nostr.Event     { return c.history }
func (c *relayConnection) Events() <-chan nostr.Event { return c.events }
func (c *relayConnection) Close() {
	c.once.Do(func() {
		for _, r := range c.relays {
			_ = r.Close()
		}
		c.cancel()
		c.wg.Wait()
	})
}
func (c *relayConnection) Publish(ctx context.Context, e nostr.Event) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	results := make(chan error, len(c.relays))
	for _, r := range c.relays {
		go func(r *nostr.Relay) { results <- r.Publish(ctx, e) }(r)
	}
	var errs []error
	for range c.relays {
		select {
		case err := <-results:
			if err == nil {
				return nil
			}
			errs = append(errs, err)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return fmt.Errorf("mostro: no relay acknowledged publication: %w", errors.Join(errs...))
}
func (t RelayTransport) Open(ctx context.Context, f nostr.Filter) (Connection, error) {
	if len(t.Relays) == 0 {
		return nil, fmt.Errorf("mostro: no response subscription available")
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &relayConnection{cancel: cancel, events: make(chan nostr.Event, 256)}
	replayCtx, stopReplay := context.WithTimeout(ctx, 12*time.Second)
	defer stopReplay()

	// Dial all configured relays in parallel with a bounded connect timeout.
	// Unreachable/dead relays (DNS/connection errors) are skipped as long as at
	// least one relay connects, while every connected relay must complete its
	// EOSE replay without closing or truncating.
	dialTimeout := 5 * time.Second
	if dl, ok := replayCtx.Deadline(); ok {
		if rem := time.Until(dl); rem < dialTimeout {
			dialTimeout = rem
		}
	}
	type dialResult struct {
		url   string
		relay *nostr.Relay
		err   error
	}
	dialed := make(chan dialResult, len(t.Relays))
	for _, rawURL := range t.Relays {
		go func(url string) {
			// Pass a background context to go-nostr so Relay.Close() is the sole
			// closer of the connection (avoiding a go-nostr v0.52 data race
			// between external ctx cancellation and explicit Relay.Close()).
			r, err := nostr.RelayConnect(context.Background(), url)
			if err != nil {
				dialed <- dialResult{url: url, err: fmt.Errorf("%s: %w", url, err)}
				return
			}
			dialed <- dialResult{url: url, relay: r}
		}(rawURL)
	}
	var dialErrs []error
	connected := make([]*nostr.Relay, 0, len(t.Relays))
	dialTimer := time.NewTimer(dialTimeout)
	defer dialTimer.Stop()
	remaining := len(t.Relays)
	for remaining > 0 {
		select {
		case res := <-dialed:
			remaining--
			if res.err != nil {
				dialErrs = append(dialErrs, res.err)
				continue
			}
			connected = append(connected, res.relay)
		case <-dialTimer.C:
			dialErrs = append(dialErrs, fmt.Errorf("relay dial timeout after %s", dialTimeout))
			// Drain late-connecting relays asynchronously and close them cleanly.
			go func(left int) {
				for left > 0 {
					res := <-dialed
					left--
					if res.relay != nil {
						_ = res.relay.Close()
					}
				}
			}(remaining)
			remaining = 0
		}
	}
	if len(connected) == 0 {
		c.Close()
		return nil, fmt.Errorf("mostro: incomplete relay replay: %w", errors.Join(dialErrs...))
	}
	c.relays = connected

	type subResult struct {
		sub     *nostr.Subscription
		history []nostr.Event
		err     error
	}
	replays := make(chan subResult, len(connected))
	for _, r := range connected {
		sub, err := r.Subscribe(ctx, nostr.Filters{f})
		if err != nil {
			c.Close()
			return nil, fmt.Errorf("mostro: incomplete relay replay: %w", err)
		}
		go func(sub *nostr.Subscription) {
			var history []nostr.Event
			count := 0
			for {
				select {
				case e, ok := <-sub.Events:
					if !ok {
						sub.Unsub()
						replays <- subResult{err: fmt.Errorf("subscription closed before EOSE")}
						return
					}
					count++
					// A full page does not establish complete history. Never act on
					// a possibly truncated replay; an operator can investigate it.
					if f.Limit > 0 && count >= f.Limit {
						sub.Unsub()
						replays <- subResult{err: fmt.Errorf("relay replay reached its limit")}
						return
					}
					history = append(history, *e)
				case <-sub.EndOfStoredEvents:
					replays <- subResult{sub: sub, history: history}
					return
				case reason := <-sub.ClosedReason:
					sub.Unsub()
					replays <- subResult{err: fmt.Errorf("subscription closed: %s", reason)}
					return
				case <-replayCtx.Done():
					sub.Unsub()
					replays <- subResult{err: replayCtx.Err()}
					return
				}
			}
		}(sub)
	}

	var replayErr error
	readySubs := make([]*nostr.Subscription, 0, len(connected))
	for range connected {
		res := <-replays
		if res.err != nil {
			if replayErr == nil {
				replayErr = res.err
			}
			continue
		}
		c.history = append(c.history, res.history...)
		readySubs = append(readySubs, res.sub)
	}
	if replayErr != nil {
		for _, sub := range readySubs {
			sub.Unsub()
		}
		c.Close()
		return nil, fmt.Errorf("mostro: incomplete relay replay: %w", replayErr)
	}
	for _, sub := range readySubs {
		sub := sub
		// Subscribe synchronously writes REQ on this same connection before Publish.
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			defer sub.Unsub()
			for {
				select {
				case e, ok := <-sub.Events:
					if !ok {
						return
					}
					select {
					case c.events <- *e:
					case <-ctx.Done():
						return
					}
				case <-ctx.Done():
					return
				case <-sub.ClosedReason:
					return
				}
			}
		}()
	}
	go func() { c.wg.Wait(); close(c.events) }()
	return c, nil
}

// Query shares Open's all-relay EOSE barrier. A partial relay result cannot
// establish that an order is current or that a trade has no cancellation.
func (t RelayTransport) Query(ctx context.Context, f nostr.Filter) ([]nostr.Event, error) {
	c, err := t.Open(ctx, f)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var out []nostr.Event
	for _, e := range c.History() {
		if f.Matches(&e) && validEvent(e) {
			out = append(out, e)
		}
	}
	return out, nil
}
func validEvent(e nostr.Event) bool {
	if len(e.Content) > 65536 || !e.CheckID() {
		return false
	}
	ok, err := e.CheckSignature()
	return err == nil && ok
}

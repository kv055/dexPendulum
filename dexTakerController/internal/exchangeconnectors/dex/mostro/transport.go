package mostro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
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

// Each Mostro operation owns one subscription per socket. Use go-nostr's
// wire types without Relay's unsynchronized connection and error cleanup.
// Only the reader closes its socket and signals done.
type relaySocket struct {
	conn    *websocket.Conn
	done    chan struct{}
	pending sync.Map // event ID -> chan *nostr.OKEnvelope
}

type relayConnection struct {
	cancel  context.CancelFunc
	relays  []*relaySocket
	history []nostr.Event
	events  chan nostr.Event
	wg      sync.WaitGroup
}

func (c *relayConnection) History() []nostr.Event     { return c.history }
func (c *relayConnection) Events() <-chan nostr.Event { return c.events }
func (c *relayConnection) Close() {
	c.cancel()
	c.wg.Wait()
}

func (r *relaySocket) publish(ctx context.Context, id string, raw []byte) error {
	reply := make(chan *nostr.OKEnvelope, 1)
	if _, busy := r.pending.LoadOrStore(id, reply); busy {
		return errors.New("event publication already in progress")
	}
	defer r.pending.Delete(id)
	if err := r.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		return err
	}
	select {
	case ack := <-reply:
		if !ack.OK {
			return fmt.Errorf("relay rejected event: %s", ack.Reason)
		}
		return nil
	case <-r.done:
		return errors.New("relay closed before acknowledgement")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *relayConnection) Publish(ctx context.Context, e nostr.Event) error {
	raw, err := (nostr.EventEnvelope{Event: e}).MarshalJSON()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	results := make(chan error, len(c.relays))
	for _, r := range c.relays {
		go func() { results <- r.publish(ctx, e.ID, raw) }()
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

// Keep long-lived response subscriptions alive while the reader handles
// control frames. Cancel just this socket if the relay stops responding.
func (r *relaySocket) keepAlive(ctx context.Context, stop context.CancelFunc) {
	ticker := time.NewTicker(29 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := r.conn.Ping(pingCtx)
			cancel()
			if err != nil {
				stop()
				return
			}
		}
	}
}

type relayReplay struct {
	socket  *relaySocket
	history []nostr.Event
	err     error
}

// readSubscription receives history and live replies in wire order. The
// operation owns a dedicated socket, so a single fixed subscription ID is
// sufficient. No publication is possible until every connected relay sent EOSE.
func (r *relaySocket) readSubscription(ctx, replayCtx context.Context, f nostr.Filter, ready chan<- relayReplay, events chan<- nostr.Event) {
	defer close(r.done)
	defer r.conn.CloseNow()
	const subID = "mostro"
	replay := relayReplay{socket: r}
	fail := func(err error) {
		if ready != nil {
			replay.err = err
			ready <- replay
		}
	}
	req, err := (nostr.ReqEnvelope{SubscriptionID: subID, Filters: nostr.Filters{f}}).MarshalJSON()
	if err == nil {
		err = r.conn.Write(replayCtx, websocket.MessageText, req)
	}
	if err != nil {
		fail(err)
		return
	}
	parser := nostr.NewMessageParser()
	readCtx := replayCtx
	for {
		_, raw, err := r.conn.Read(readCtx)
		if err != nil {
			fail(err)
			return
		}
		if !json.Valid(raw) {
			fail(errors.New("invalid relay message"))
			return
		}
		envelope, err := parser.ParseMessage(string(raw))
		if errors.Is(err, nostr.UnknownLabel) {
			continue
		}
		if err != nil {
			fail(err)
			return
		}
		switch msg := envelope.(type) {
		case *nostr.ClosedEnvelope:
			if msg.SubscriptionID == subID {
				fail(fmt.Errorf("subscription closed: %s", msg.Reason))
				return
			}
		case *nostr.EOSEEnvelope:
			if ready != nil && string(*msg) == subID {
				ready <- replay
				ready = nil
				readCtx = ctx
			}
		case *nostr.EventEnvelope:
			if msg.SubscriptionID == nil || *msg.SubscriptionID != subID {
				continue
			}
			if !f.Matches(&msg.Event) || !validEvent(msg.Event) {
				fail(errors.New("invalid event from relay"))
				return
			}
			if ready != nil {
				replay.history = append(replay.history, msg.Event)
				if f.Limit > 0 && len(replay.history) >= f.Limit {
					fail(errors.New("relay replay reached its limit"))
					return
				}
				continue
			}
			select {
			case events <- msg.Event:
			case <-ctx.Done():
				return
			}
		case *nostr.OKEnvelope:
			if ch, ok := r.pending.Load(msg.EventID); ok {
				select {
				case ch.(chan *nostr.OKEnvelope) <- msg:
				default:
				}
			}
		}
	}
}

func (t RelayTransport) Open(ctx context.Context, f nostr.Filter) (Connection, error) {
	if len(t.Relays) == 0 {
		return nil, errors.New("mostro: no response subscription available")
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &relayConnection{cancel: cancel, events: make(chan nostr.Event, 256)}
	replayCtx, stopReplay := context.WithTimeout(ctx, 12*time.Second)
	defer stopReplay()
	dialCtx, stopDial := context.WithTimeout(replayCtx, 5*time.Second)
	defer stopDial()
	ready := make(chan relayReplay, len(t.Relays))
	for _, url := range t.Relays {
		c.wg.Go(func() {
			conn, _, err := websocket.Dial(dialCtx, nostr.NormalizeURL(url), nil)
			if err != nil {
				ready <- relayReplay{err: fmt.Errorf("%s: %w", url, err)}
				return
			}
			conn.SetReadLimit(1 << 20)
			r := &relaySocket{conn: conn, done: make(chan struct{})}
			socketCtx, stop := context.WithCancel(ctx)
			defer stop()
			c.wg.Go(func() { r.keepAlive(socketCtx, stop) })
			r.readSubscription(socketCtx, replayCtx, f, ready, c.events)
		})
	}
	var dialErrs []error
	for range t.Relays {
		result := <-ready
		// A failed dial can be skipped. An incomplete replay from a
		// connected relay cannot establish the absence of an earlier action.
		if result.socket == nil {
			dialErrs = append(dialErrs, result.err)
			continue
		}
		if result.err != nil {
			c.Close()
			return nil, fmt.Errorf("mostro: incomplete relay replay: %w", result.err)
		}
		c.relays = append(c.relays, result.socket)
		c.history = append(c.history, result.history...)
	}
	if len(c.relays) == 0 || ctx.Err() != nil {
		err := errors.Join(ctx.Err(), errors.Join(dialErrs...))
		c.Close()
		return nil, fmt.Errorf("mostro: incomplete relay replay: %w", err)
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
	// readSubscription already checked each event against f and verified
	// its ID and signature before accepting it into history.
	return c.History(), nil
}

func validEvent(e nostr.Event) bool {
	if len(e.Content) > 65536 || !e.CheckID() {
		return false
	}
	ok, err := e.CheckSignature()
	return err == nil && ok
}

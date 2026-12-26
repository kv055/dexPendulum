// Package nostrreq is a short-lived NIP-01 REQ client. Snapshot and fee
// lookups open a WebSocket via go-nostr, collect events until EOSE or timeout,
// then close. It is not a long-lived relay pool.
package nostrreq

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
)

const (
	defaultQueryTimeout = 12 * time.Second
	maxEventsPerRelay   = 5000
	maxRelayFrameBytes  = 4 << 20
)

// Relays used for the public NIP-69 book. Snapshot and fee lookups share these.
// Extra live relays make the merged book more robust; completeness does not
// require every URL to EOSE (see censusComplete). Dial/DNS failures are
// omitted from the completeness denominator.
var MostroRelays = []string{
	"wss://relay.mostro.network",
	"wss://nos.lol",
	"wss://mostro-p2p.tech",
	"wss://relay.damus.io",
	"wss://relay.snort.social",
	"wss://relay.primal.net",
}

// Event is the subset of a Nostr event needed to ingest NIP-69 order books.
type Event struct {
	ID        string     `json:"id"`
	PubKey    string     `json:"pubkey"`
	CreatedAt int64      `json:"created_at"`
	Kind      int        `json:"kind"`
	Tags      [][]string `json:"tags"`
	Content   string     `json:"content"`
	Sig       string     `json:"sig"`
}

// ValidSignature verifies both the canonical NIP-01 event id and its Schnorr
// signature. Public order-book data is an execution input, so callers must not
// allow an unsigned or forged replaceable event to supersede valid state.
func (e Event) ValidSignature() bool {
	tags := make(nostr.Tags, len(e.Tags))
	for i := range e.Tags {
		tags[i] = nostr.Tag(e.Tags[i])
	}
	event := nostr.Event{
		ID: e.ID, PubKey: e.PubKey, CreatedAt: nostr.Timestamp(e.CreatedAt),
		Kind: e.Kind, Content: e.Content, Sig: e.Sig,
		Tags: tags,
	}
	if !event.CheckID() {
		return false
	}
	ok, err := event.CheckSignature()
	return err == nil && ok
}

// TagValue returns the first value for tag name, or "".
func (e Event) TagValue(name string) string {
	for _, tag := range e.Tags {
		if len(tag) >= 2 && tag[0] == name {
			return tag[1]
		}
	}
	return ""
}

// TagValues returns every value after the tag name.
func (e Event) TagValues(name string) []string {
	for _, tag := range e.Tags {
		if len(tag) >= 2 && tag[0] == name {
			out := make([]string, 0, len(tag)-1)
			out = append(out, tag[1:]...)
			return out
		}
	}
	return nil
}

// RelayStat is one relay's outcome from a Query.
type RelayStat struct {
	URL       string
	Events    int
	EOSE      bool
	Err       error
	Connected bool
}

// QueryResult is the merged book plus per-relay census stats.
type QueryResult struct {
	Events    []Event
	Complete  bool
	Relays    []RelayStat
	Connected int
	EOSE      int
}

// Query sends one REQ to each relay and merges the results.
// complete is true when at least two relays sent EOSE, or when every
// successfully dialed relay sent EOSE (so a 1-relay list can still complete).
// Dial/DNS failures are not counted in that denominator. err is set only when
// every relay fails, in which case events is empty.
func Query(ctx context.Context, relays []string, filter map[string]any) ([]Event, bool, error) {
	res, err := QueryWithStats(ctx, relays, filter)
	return res.Events, res.Complete, err
}

// QueryWithStats is Query plus per-relay stats for census logs.
func QueryWithStats(ctx context.Context, relays []string, filter map[string]any) (QueryResult, error) {
	if len(relays) == 0 {
		return QueryResult{}, fmt.Errorf("no relays")
	}
	nostrFilter, err := toNostrFilter(filter)
	if err != nil {
		return QueryResult{}, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultQueryTimeout)
		defer cancel()
	}

	type relayResult struct {
		idx    int
		events []Event
		stat   RelayStat
	}
	results := make(chan relayResult, len(relays))
	var wg sync.WaitGroup
	for i, relay := range relays {
		wg.Add(1)
		go func(i int, url string) {
			defer wg.Done()
			events, eose, connected, err := queryRelay(ctx, url, nostrFilter)
			results <- relayResult{
				idx:    i,
				events: events,
				stat: RelayStat{
					URL:       url,
					Events:    len(events),
					EOSE:      eose,
					Err:       err,
					Connected: connected,
				},
			}
		}(i, relay)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	stats := make([]RelayStat, len(relays))
	var all []Event
	okCount := 0
	var lastErr error
	for result := range results {
		stats[result.idx] = result.stat
		if result.stat.Err != nil {
			lastErr = result.stat.Err
			continue
		}
		okCount++
		all = append(all, result.events...)
	}
	connected, eoseCount := countCensus(stats)
	out := QueryResult{
		Relays:    stats,
		Connected: connected,
		EOSE:      eoseCount,
		Complete:  censusComplete(connected, eoseCount),
	}
	if okCount == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("all relays failed")
		}
		return out, lastErr
	}
	verified := all[:0]
	for _, event := range all {
		if event.ValidSignature() {
			verified = append(verified, event)
		}
	}
	out.Events = mergeAddressable(verified)
	return out, nil
}

func toNostrFilter(raw map[string]any) (nostr.Filter, error) {
	if len(raw) == 0 {
		return nostr.Filter{}, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nostr.Filter{}, fmt.Errorf("marshal nostr filter: %w", err)
	}
	var out nostr.Filter
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nostr.Filter{}, fmt.Errorf("unmarshal nostr filter: %w", err)
	}
	return out, nil
}

func countCensus(stats []RelayStat) (connected, eose int) {
	for _, s := range stats {
		if s.Connected {
			connected++
		}
		if s.EOSE {
			eose++
		}
	}
	return connected, eose
}

// censusComplete is true if two relays finished (robust union) or every
// connected relay sent EOSE. Relays that never dialed are ignored.
func censusComplete(connected, eose int) bool {
	return eose >= 2 || (connected >= 1 && eose == connected)
}

func queryRelay(ctx context.Context, url string, filter nostr.Filter) ([]Event, bool, bool, error) {
	header := http.Header{}
	header.Set("User-Agent", "dexarb-snapshot/nip69")

	// Use coder/websocket directly with go-nostr's NIP-01 envelopes and filter
	// matching rather than go-nostr v0.52's Relay.Close, which has an upstream
	// data race between connectionContext.Done() and close().
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return nil, false, false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxRelayFrameBytes)

	subID := newSubID()
	reqPayload, err := (nostr.ReqEnvelope{
		SubscriptionID: subID,
		Filters:        nostr.Filters{filter},
	}).MarshalJSON()
	if err != nil {
		return nil, false, true, err
	}
	if err := conn.Write(ctx, websocket.MessageText, reqPayload); err != nil {
		return nil, false, true, err
	}

	closeSub := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if payload, err := nostr.CloseEnvelope(subID).MarshalJSON(); err == nil {
			_ = conn.Write(closeCtx, websocket.MessageText, payload)
		}
	}

	parser := nostr.NewMessageParser()
	var events []Event
	for {
		_, payload, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				closeSub()
				return events, false, true, nil
			}
			if len(events) > 0 {
				return events, false, true, nil
			}
			return nil, false, true, err
		}
		env, err := parser.ParseMessage(string(payload))
		if err != nil {
			continue
		}
		switch msg := env.(type) {
		case *nostr.EventEnvelope:
			if msg.SubscriptionID == nil || *msg.SubscriptionID != subID {
				continue
			}
			if msg.Event.ID == "" || !filter.Matches(&msg.Event) {
				continue
			}
			if len(events) < maxEventsPerRelay {
				events = append(events, fromNostrEvent(&msg.Event))
			}
		case *nostr.EOSEEnvelope:
			if string(*msg) != subID {
				continue
			}
			closeSub()
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return events, true, true, nil
		case *nostr.ClosedEnvelope:
			if msg.SubscriptionID != subID {
				continue
			}
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return events, false, true, nil
		}
	}
}

func newSubID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("snap%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

func fromNostrEvent(ev *nostr.Event) Event {
	tags := make([][]string, len(ev.Tags))
	for i := range ev.Tags {
		tags[i] = append([]string(nil), ev.Tags[i]...)
	}
	return Event{
		ID:        ev.ID,
		PubKey:    ev.PubKey,
		CreatedAt: int64(ev.CreatedAt),
		Kind:      ev.Kind,
		Tags:      tags,
		Content:   ev.Content,
		Sig:       ev.Sig,
	}
}

func mergeAddressable(events []Event) []Event {
	type key struct {
		pub string
		d   string
		id  string
	}
	best := make(map[key]Event, len(events))
	order := make([]key, 0, len(events))
	for _, event := range events {
		k := key{pub: event.PubKey, id: event.ID}
		if event.Kind >= 30000 && event.Kind < 40000 {
			k.d = event.TagValue("d")
			k.id = ""
		}
		prev, ok := best[k]
		if !ok {
			best[k] = event
			order = append(order, k)
			continue
		}
		if event.CreatedAt > prev.CreatedAt || (event.CreatedAt == prev.CreatedAt && event.ID > prev.ID) {
			best[k] = event
		}
	}
	out := make([]Event, 0, len(order))
	for _, k := range order {
		out = append(out, best[k])
	}
	return out
}

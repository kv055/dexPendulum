package main

import (
	"context"
	"fmt"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
)

const maxCachedMakers = 10_000

// makerCache remembers one looked-up value per maker between snapshot pushes.
// An outdated value is refetched but stays available when that fetch fails,
// which is why this is a plain LRU with timestamps and not an expiring one.
type makerCache[V any] struct {
	name     string
	ttl      time.Duration
	fetchCap int // cache-miss lookups per snapshot cycle, run sequentially
	fetch    func(ctx context.Context, makerID string) (V, error)
	entries  *lru.Cache[string, makerCacheEntry[V]]
}

type makerCacheEntry[V any] struct {
	value     V
	fetchedAt time.Time
}

func newMakerCache[V any](name string, ttl time.Duration, fetchCap int, fetch func(context.Context, string) (V, error)) *makerCache[V] {
	// lru.New only fails for a non-positive size.
	entries, _ := lru.New[string, makerCacheEntry[V]](maxCachedMakers)
	return &makerCache[V]{name: name, ttl: ttl, fetchCap: fetchCap, fetch: fetch, entries: entries}
}

// resolve returns the value of every maker in targets (offer ID to maker ID)
// that is cached or could be fetched this cycle. Makers without any value are
// left out, so their offers keep no rating rather than a wrong one.
func (c *makerCache[V]) resolve(ctx context.Context, targets map[int64]string) map[string]V {
	resolved := make(map[string]V)
	makers := make([]string, 0, len(targets))
	for _, id := range targets {
		makers = append(makers, id)
		if e, ok := c.entries.Get(id); ok && time.Since(e.fetchedAt) < c.ttl {
			resolved[id] = e.value
		}
	}
	isCached := func(id string) bool {
		_, ok := resolved[id]
		return ok
	}
	for _, id := range pickUncachedFetchQueue(makers, isCached, c.fetchCap) {
		value, err := c.fetch(ctx, id)
		if err == nil {
			c.entries.Add(id, makerCacheEntry[V]{value: value, fetchedAt: time.Now()})
			resolved[id] = value
		} else if stale, ok := c.entries.Get(id); ok {
			resolved[id] = stale.value
		} else {
			fmt.Printf("[%s] fetch failed for %s: %v\n", c.name, id, err)
		}
	}
	return resolved
}

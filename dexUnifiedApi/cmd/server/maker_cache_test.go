package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMakerCacheServesStaleValueWhenRefetchFails(t *testing.T) {
	calls, fail := 0, false
	cache := newMakerCache("test", time.Hour, 2, func(_ context.Context, id string) (string, error) {
		calls++
		if fail {
			return "", errors.New("down")
		}
		return "rating of " + id, nil
	})
	targets := map[int64]string{1: "alice", 2: "alice"}

	for range 2 {
		if got := cache.resolve(t.Context(), targets); got["alice"] != "rating of alice" {
			t.Fatalf("resolved %v", got)
		}
	}
	if calls != 1 {
		t.Fatalf("fetched %d times within the TTL, want 1", calls)
	}

	cache.ttl, fail = 0, true
	got := cache.resolve(t.Context(), map[int64]string{1: "alice", 3: "bob"})
	if calls != 3 || got["alice"] != "rating of alice" {
		t.Fatalf("after failed refetch: calls %d, resolved %v", calls, got)
	}
	if _, ok := got["bob"]; ok {
		t.Fatal("a maker that was never fetched must stay unresolved")
	}
}

func TestMakerCacheCapsFetchesPerCycle(t *testing.T) {
	calls := 0
	cache := newMakerCache("test", time.Hour, 2, func(_ context.Context, id string) (string, error) {
		calls++
		return id, nil
	})
	targets := map[int64]string{1: "a", 2: "b", 3: "c"}
	if got := cache.resolve(t.Context(), targets); len(got) != 2 || calls != 2 {
		t.Fatalf("first cycle: %d fetches, resolved %v", calls, got)
	}
	if got := cache.resolve(t.Context(), targets); len(got) != 3 || calls != 3 {
		t.Fatalf("second cycle: %d fetches, resolved %v", calls, got)
	}
}

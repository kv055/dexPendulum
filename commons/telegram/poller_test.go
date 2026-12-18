package telegram_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"commons/telegram"
	"commons/telegram/telegramtest"
)

type memOffsets struct {
	mu      sync.Mutex
	offsets map[int64]int64
}

func newMemOffsets() *memOffsets { return &memOffsets{offsets: map[int64]int64{}} }

func (m *memOffsets) LoadOffset(_ context.Context, botID int64) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.offsets[botID]
	return v, ok, nil
}

func (m *memOffsets) SaveOffset(_ context.Context, botID, offset int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offsets[botID] = offset
	return nil
}

func (m *memOffsets) get(botID int64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.offsets[botID]
}

const testToken = "4242:secret"

func callback(id int64, data string) string {
	return fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"cb%d","from":{"id":7},"data":%q,"message":{"message_id":1,"chat":{"id":7,"type":"private"}}}}`, id, id, data)
}

func eventually(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func newTestPoller(bot *telegramtest.FakeBot, settings telegram.PollerSettings, offsets telegram.OffsetStore, handle telegram.UpdateHandler) *telegram.UpdatePoller {
	p := telegram.NewUpdatePoller(settings, offsets, handle, bot.HTTPClient(), nil)
	p.PollTimeout = 0
	p.IdleInterval = 10 * time.Millisecond
	p.RetryBackoff = 5 * time.Millisecond
	p.MaxAttempts = 3
	return p
}

func TestUpdatePollerHandlesInOrderAndPersistsOffset(t *testing.T) {
	bot := telegramtest.New()
	defer bot.Close()
	bot.SetWebhookURL("https://old.example/hook")
	offsets := newMemOffsets()
	offsets.offsets[4242] = 10 // previously polled: no backlog skip
	bot.Push(callback(10, "pay:yes:a"), callback(11, "reply:x:1"))

	var mu sync.Mutex
	var seen []string
	p := newTestPoller(bot, func() (string, bool) { return testToken, true }, offsets, func(_ context.Context, u telegram.ReceivedUpdate) error {
		mu.Lock()
		seen = append(seen, u.CallbackQuery.Data)
		mu.Unlock()
		if len(u.Raw) == 0 {
			t.Error("raw update missing")
		}
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)

	eventually(t, func() bool { return offsets.get(4242) == 12 }, "offset 12")
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "pay:yes:a" || seen[1] != "reply:x:1" {
		t.Fatalf("handled = %v", seen)
	}
	if len(bot.Calls("deleteWebhook")) == 0 || bot.WebhookURL() != "" {
		t.Fatal("poller must delete the webhook before polling")
	}
}

func TestUpdatePollerResumesFromStoredOffsetAfterRestart(t *testing.T) {
	bot := telegramtest.New()
	defer bot.Close()
	offsets := newMemOffsets()
	offsets.offsets[4242] = 6
	bot.Push(callback(5, "pay:yes:old"), callback(6, "pay:yes:new"))

	var handled atomic.Int64
	p := newTestPoller(bot, func() (string, bool) { return testToken, true }, offsets, func(_ context.Context, u telegram.ReceivedUpdate) error {
		if u.UpdateID == 5 {
			t.Error("update below the stored offset was replayed")
		}
		handled.Add(1)
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	eventually(t, func() bool { return offsets.get(4242) == 7 }, "offset 7")
	if handled.Load() != 1 {
		t.Fatalf("handled %d updates, want 1", handled.Load())
	}
}

func TestUpdatePollerFirstActivationSkipsBacklog(t *testing.T) {
	bot := telegramtest.New()
	defer bot.Close()
	offsets := newMemOffsets()
	bot.Push(callback(20, "pay:yes:stale"), callback(21, "pay:yes:stale2"))

	var handled atomic.Int64
	p := newTestPoller(bot, func() (string, bool) { return testToken, true }, offsets, func(context.Context, telegram.ReceivedUpdate) error {
		handled.Add(1)
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	eventually(t, func() bool { return offsets.get(4242) == 22 }, "backlog skipped")
	bot.Push(callback(22, "pay:yes:fresh"))
	eventually(t, func() bool { return offsets.get(4242) == 23 }, "fresh update handled")
	if handled.Load() != 1 {
		t.Fatalf("handled %d updates, want only the fresh one", handled.Load())
	}
}

func TestUpdatePollerRetriesFailedUpdateBeforeAdvancing(t *testing.T) {
	bot := telegramtest.New()
	defer bot.Close()
	offsets := newMemOffsets()
	offsets.offsets[4242] = 1
	bot.Push(callback(1, "pay:yes:a"))

	var calls atomic.Int64
	p := newTestPoller(bot, func() (string, bool) { return testToken, true }, offsets, func(context.Context, telegram.ReceivedUpdate) error {
		if calls.Add(1) < 2 {
			if offsets.get(4242) != 1 {
				t.Error("offset advanced before the update was handled")
			}
			return errors.New("fiat-controller down")
		}
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	eventually(t, func() bool { return offsets.get(4242) == 2 }, "offset after retry")
	if calls.Load() != 2 {
		t.Fatalf("handler calls = %d, want 2", calls.Load())
	}
}

func TestUpdatePollerSkipsUpdateAfterMaxAttempts(t *testing.T) {
	bot := telegramtest.New()
	defer bot.Close()
	offsets := newMemOffsets()
	offsets.offsets[4242] = 1
	bot.Push(callback(1, "pay:yes:poison"), callback(2, "reply:x:1"))

	var good atomic.Bool
	p := newTestPoller(bot, func() (string, bool) { return testToken, true }, offsets, func(_ context.Context, u telegram.ReceivedUpdate) error {
		if u.UpdateID == 1 {
			return errors.New("always fails")
		}
		good.Store(true)
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	eventually(t, func() bool { return offsets.get(4242) == 3 && good.Load() }, "poison update skipped")
}

func TestUpdatePollerInactiveDoesNotTouchTelegram(t *testing.T) {
	bot := telegramtest.New()
	defer bot.Close()
	bot.SetWebhookURL("https://public.example/telegram-webhook")
	p := newTestPoller(bot, func() (string, bool) { return testToken, false }, newMemOffsets(), func(context.Context, telegram.ReceivedUpdate) error {
		t.Error("inactive poller handled an update")
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	p.Run(ctx)
	if n := len(bot.Calls("")); n != 0 {
		t.Fatalf("inactive poller made %d Bot API calls", n)
	}
	if bot.WebhookURL() == "" {
		t.Fatal("inactive poller removed the webhook")
	}
}

func TestUpdatePollerStopsAndStartsOnReload(t *testing.T) {
	bot := telegramtest.New()
	defer bot.Close()
	offsets := newMemOffsets()
	offsets.offsets[4242] = 1
	var active atomic.Bool
	active.Store(true)
	var handled atomic.Int64
	p := newTestPoller(bot, func() (string, bool) { return testToken, active.Load() }, offsets, func(context.Context, telegram.ReceivedUpdate) error {
		handled.Add(1)
		return nil
	})
	p.IdleInterval = time.Hour // only Reload may wake an idle poller
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	eventually(t, func() bool { return len(bot.Calls("getUpdates")) > 0 }, "polling")

	active.Store(false)
	p.Reload()
	time.Sleep(50 * time.Millisecond)
	before := len(bot.Calls("getUpdates"))
	time.Sleep(50 * time.Millisecond)
	if after := len(bot.Calls("getUpdates")); after != before {
		t.Fatalf("poller kept polling after switching to webhook mode (%d → %d)", before, after)
	}

	bot.Push(callback(1, "reply:x:1"))
	active.Store(true)
	p.Reload()
	eventually(t, func() bool { return handled.Load() == 1 }, "resumed polling")
}

func TestUpdatePollerReattachesOnConflict(t *testing.T) {
	bot := telegramtest.New()
	defer bot.Close()
	offsets := newMemOffsets()
	offsets.offsets[4242] = 1
	p := newTestPoller(bot, func() (string, bool) { return testToken, true }, offsets, func(context.Context, telegram.ReceivedUpdate) error { return nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	eventually(t, func() bool { return len(bot.Calls("deleteWebhook")) == 1 }, "first attach")
	bot.SetWebhookURL("https://someone.else/hook")
	eventually(t, func() bool { return len(bot.Calls("deleteWebhook")) == 2 }, "re-attach after 409")
}

func TestBotID(t *testing.T) {
	if got := telegram.BotID("123456:ABC-def"); got != 123456 {
		t.Fatalf("BotID = %d", got)
	}
	if got := telegram.BotID("garbage"); got != 0 {
		t.Fatalf("BotID(garbage) = %d", got)
	}
}

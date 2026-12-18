package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"commons/telegram"
	"commons/telegram/telegramtest"
	"dexTakerController/internal/db"
)

const (
	testBotToken = "4242:secret"
	testChatID   = "7"
	testSecret   = "hook-secret"
)

// fakeFiat records what the fiat-controller's /telegram-webhook receives.
type fakeFiat struct {
	mu      sync.Mutex
	bodies  []string
	secrets []string
	status  int
}

func (f *fakeFiat) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.bodies = append(f.bodies, string(raw))
	f.secrets = append(f.secrets, r.Header.Get("X-Telegram-Bot-Api-Secret-Token"))
	status := f.status
	f.mu.Unlock()
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
}

func (f *fakeFiat) received() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

type updateTestEnv struct {
	bot    *telegramtest.FakeBot
	fiat   *fakeFiat
	server *Server
	store  *telegram.Store
}

func newUpdateTestEnv(t *testing.T, webhookURL string) *updateTestEnv {
	t.Helper()
	telegram.SetWebhookSecret(testSecret)
	t.Cleanup(func() { telegram.SetWebhookSecret("") })
	bot := telegramtest.New()
	t.Cleanup(bot.Close)
	fiat := &fakeFiat{}
	fiatSrv := httptest.NewServer(fiat)
	t.Cleanup(fiatSrv.Close)

	store := telegram.NewStore(telegram.Config{Token: testBotToken, ChatID: testChatID, WebhookURL: webhookURL}, bot.HTTPClient())
	relay := telegram.NewChatRelay(store.Client(), nil)
	repo := &fakeTelegramSettingsRepo{row: db.TelegramSettings{BotToken: testBotToken, ChatID: testChatID}}
	s := (&Server{}).
		WithTelegramRelay(relay).
		WithTelegramSettings(repo, store).
		WithTelegramFiatForward(fiatSrv.URL+"/telegram-webhook", nil)
	return &updateTestEnv{bot: bot, fiat: fiat, server: s, store: store}
}

func callbackUpdate(id int64, fromID int64, data string) string {
	return `{"update_id":` + itoa(id) + `,"callback_query":{"id":"cb","from":{"id":` + itoa(fromID) +
		`},"data":"` + data + `","message":{"message_id":3,"chat":{"id":` + itoa(fromID) + `,"type":"private"}}}}`
}

func itoa(v int64) string { b, _ := json.Marshal(v); return string(b) }

func decodeReceived(t *testing.T, raw string) telegram.ReceivedUpdate {
	t.Helper()
	var u telegram.Update
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatal(err)
	}
	return telegram.ReceivedUpdate{Update: u, Raw: json.RawMessage(raw)}
}

func TestTelegramUpdateTakerCallbackHandledLocally(t *testing.T) {
	env := newUpdateTestEnv(t, "")
	if err := env.server.HandleTelegramUpdate(context.Background(), decodeReceived(t, callbackUpdate(1, 7, "reply:bisq:42"))); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if got := env.fiat.received(); len(got) != 0 {
		t.Fatalf("taker callback was forwarded to fiat: %v", got)
	}
	answers := env.bot.Calls("answerCallbackQuery")
	if len(answers) != 1 || !strings.Contains(answers[0].Body["text"].(string), "bisq #42") {
		t.Fatalf("relay did not answer the callback: %+v", answers)
	}
}

func TestTelegramUpdateFiatCallbackForwardedWithSecret(t *testing.T) {
	env := newUpdateTestEnv(t, "")
	for i, data := range []string{"pay:yes:1z", "yes:abc", "no:abc", "pick:abc:5"} {
		raw := callbackUpdate(int64(i+1), 7, data)
		if err := env.server.HandleTelegramUpdate(context.Background(), decodeReceived(t, raw)); err != nil {
			t.Fatalf("handle %s: %v", data, err)
		}
		got := env.fiat.received()
		if len(got) != i+1 || got[i] != raw {
			t.Fatalf("%s: fiat received %v, want the raw update", data, got)
		}
		if env.fiat.secrets[i] != testSecret {
			t.Fatalf("%s: forwarded without the webhook secret", data)
		}
	}
	if n := len(env.bot.Calls("answerCallbackQuery")); n != 0 {
		t.Fatalf("taker answered %d fiat callbacks itself", n)
	}
}

func TestTelegramUpdateForwardFailureIsRetryable(t *testing.T) {
	env := newUpdateTestEnv(t, "")
	env.fiat.status = http.StatusUnauthorized
	if err := env.server.HandleTelegramUpdate(context.Background(), decodeReceived(t, callbackUpdate(1, 7, "pay:yes:1z"))); err == nil {
		t.Fatal("expected an error so the update is redelivered")
	}
	telegram.SetWebhookSecret("")
	env.fiat.status = 0
	if err := env.server.HandleTelegramUpdate(context.Background(), decodeReceived(t, callbackUpdate(2, 7, "pay:yes:1z"))); err == nil {
		t.Fatal("forwarding without a secret must fail instead of being rejected silently")
	}
}

func TestTelegramUpdateForeignUserIgnored(t *testing.T) {
	env := newUpdateTestEnv(t, "")
	for _, raw := range []string{
		callbackUpdate(1, 666, "pay:yes:1z"),
		callbackUpdate(2, 666, "reply:bisq:42"),
		`{"update_id":3,"message":{"message_id":9,"from":{"id":666},"text":"hi","chat":{"id":666,"type":"private"},"reply_to_message":{"message_id":8,"text":"[bisq #42] x"}}}`,
	} {
		if err := env.server.HandleTelegramUpdate(context.Background(), decodeReceived(t, raw)); err != nil {
			t.Fatalf("foreign update must be dropped, not retried: %v", err)
		}
	}
	if got := env.fiat.received(); len(got) != 0 {
		t.Fatalf("foreign callback forwarded: %v", got)
	}
	if n := len(env.bot.Calls("")); n != 0 {
		t.Fatalf("foreign updates caused %d Bot API calls", n)
	}
}

func TestTelegramWebhookRoutesFiatCallbacksAndAsksForRedelivery(t *testing.T) {
	env := newUpdateTestEnv(t, "https://public.example/telegram-webhook")
	post := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, "/telegram-webhook", strings.NewReader(body))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", testSecret)
		rec := httptest.NewRecorder()
		env.server.handleTelegramWebhook(rec, req)
		return rec.Code
	}
	if code := post(callbackUpdate(1, 7, "pay:no:1z")); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if len(env.fiat.received()) != 1 {
		t.Fatal("webhook mode must forward fiat callbacks too")
	}
	env.fiat.status = http.StatusBadGateway
	if code := post(callbackUpdate(2, 7, "pay:no:1z")); code != http.StatusInternalServerError {
		t.Fatalf("failed forward status = %d, want 500 so Telegram redelivers", code)
	}
}

type memOffsetStore struct {
	mu sync.Mutex
	m  map[int64]int64
}

func (m *memOffsetStore) LoadOffset(_ context.Context, bot int64) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.m[bot]
	return v, ok, nil
}

func (m *memOffsetStore) SaveOffset(_ context.Context, bot, off int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.m[bot] = off
	return nil
}

func (m *memOffsetStore) get(bot int64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.m[bot]
}

// TestTelegramPollerEndToEnd wires the real poller to the dispatcher against a
// fake Telegram: taker callback answered locally, fiat callback forwarded,
// foreign press dropped, offset persisted past all three.
func TestTelegramPollerEndToEnd(t *testing.T) {
	env := newUpdateTestEnv(t, "")
	offsets := &memOffsetStore{m: map[int64]int64{4242: 1}}
	poller := telegram.NewUpdatePoller(func() (string, bool) {
		cfg := env.store.Get()
		return cfg.Token, cfg.WebhookURL == ""
	}, offsets, env.server.HandleTelegramUpdate, env.bot.HTTPClient(), nil)
	poller.PollTimeout = 0
	poller.RetryBackoff = 5 * time.Millisecond
	env.bot.Push(callbackUpdate(1, 7, "reply:bisq:42"), callbackUpdate(2, 7, "pay:yes:1z"), callbackUpdate(3, 666, "pay:yes:1z"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go poller.Run(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for offsets.get(4242) != 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := offsets.get(4242); got != 4 {
		t.Fatalf("persisted offset = %d, want 4", got)
	}
	if got := env.fiat.received(); len(got) != 1 || !strings.Contains(got[0], `"update_id":2`) {
		t.Fatalf("fiat received %v", got)
	}
	if n := len(env.bot.Calls("answerCallbackQuery")); n != 1 {
		t.Fatalf("answerCallbackQuery calls = %d, want 1 (taker callback only)", n)
	}
}

func TestTelegramPollerIdleInWebhookMode(t *testing.T) {
	env := newUpdateTestEnv(t, "https://public.example/telegram-webhook")
	poller := telegram.NewUpdatePoller(func() (string, bool) {
		cfg := env.store.Get()
		return cfg.Token, cfg.WebhookURL == ""
	}, &memOffsetStore{m: map[int64]int64{}}, env.server.HandleTelegramUpdate, env.bot.HTTPClient(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	poller.Run(ctx)
	if n := len(env.bot.Calls("")); n != 0 {
		t.Fatalf("webhook mode made %d Bot API calls (getUpdates/deleteWebhook)", n)
	}
}

func TestTelegramPairingWorksWithoutWebhookViaUpdates(t *testing.T) {
	env := newUpdateTestEnv(t, "")
	env.store.Set(telegram.Config{Token: testBotToken}) // not paired yet
	env.server.telegramPairing = &telegramPairing{nonce: "n0nce", expiresAt: time.Now().Add(time.Minute)}
	repo := env.server.telegramSettingsRepo.(*fakeTelegramSettingsRepo)
	repo.updated = db.TelegramSettings{BotToken: testBotToken, ChatID: "555"}
	var changed bool
	env.server.OnTelegramConfigChange(func(db.TelegramSettings) { changed = true })

	raw := `{"update_id":1,"message":{"message_id":1,"from":{"id":555},"text":"/start connect_n0nce","chat":{"id":555,"type":"private"}}}`
	if err := env.server.HandleTelegramUpdate(context.Background(), decodeReceived(t, raw)); err != nil {
		t.Fatalf("pairing: %v", err)
	}
	if repo.update.ChatID == nil || *repo.update.ChatID != "555" {
		t.Fatalf("chat id not stored: %+v", repo.update)
	}
	if !changed {
		t.Fatal("config change hook not called (poller would not reload)")
	}
}

func TestTelegramConfigPutWithoutWebhookKeepsWebhookColumn(t *testing.T) {
	repo := &fakeTelegramSettingsRepo{updated: db.TelegramSettings{BotToken: "tok", ChatID: "9"}}
	store := telegram.NewStore(telegram.Config{}, nil)
	s := (&Server{}).WithTelegramSettings(repo, store)
	req := httptest.NewRequest(http.MethodPut, "/api/telegram/config", strings.NewReader(`{"bot_token":"tok","chat_id":"9"}`))
	rec := httptest.NewRecorder()
	s.handleTelegramSettingsConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s); polling mode must allow saving", rec.Code, rec.Body.String())
	}
	if repo.update.DextakerWebhookURL != nil {
		t.Fatalf("webhook column overwritten: %q", *repo.update.DextakerWebhookURL)
	}
}

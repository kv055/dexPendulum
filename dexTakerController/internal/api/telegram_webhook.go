package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"commons/telegram"
)

// telegramSecretHeader is the header Telegram (and the update forwarder below)
// uses to prove a webhook request is authentic.
const telegramSecretHeader = "X-Telegram-Bot-Api-Secret-Token"

// WithTelegramRelay attaches the dex trade-chat relay webhook handler dependencies.
func (s *Server) WithTelegramRelay(relay *telegram.ChatRelay) *Server {
	s.telegramRelay = relay
	return s
}

// WithTelegramFiatForward sets the dexFiatController webhook that receives the
// fiat-owned callback queries (see telegram.OwnerOf). Telegram delivers every
// update of the shared bot to one consumer, which is this service.
func (s *Server) WithTelegramFiatForward(webhookURL string, client *http.Client) *Server {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	s.telegramFiatWebhookURL = strings.TrimSpace(webhookURL)
	s.telegramForwardClient = client
	return s
}

func (s *Server) handleTelegramWebhook(w http.ResponseWriter, r *http.Request) {
	if !telegram.WebhookAuthorized(r) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes))
	if err != nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	var u telegram.Update
	if err := json.Unmarshal(raw, &u); err != nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := s.HandleTelegramUpdate(r.Context(), telegram.ReceivedUpdate{Update: u, Raw: raw}); err != nil {
		// Non-2xx makes Telegram redeliver the update.
		log.Printf("telegram webhook: update %d not handled: %v", u.UpdateID, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// HandleTelegramUpdate is the single dispatcher for the shared bot's updates,
// whether they arrive via the public webhook or the getUpdates poller:
//
//   - "/start connect_<nonce>" in a private chat → bot pairing (the nonce is the
//     authorization, the chat is not configured yet)
//   - anything not from the configured chat → dropped
//   - fiat-owned callback queries (yes:/no:/pick:/pay:) → forwarded unchanged
//     to dexFiatController's /telegram-webhook
//   - everything else → the trade-chat relay
//
// A returned error means the update was not handled and must be redelivered.
func (s *Server) HandleTelegramUpdate(ctx context.Context, u telegram.ReceivedUpdate) error {
	if msg := u.Message; msg != nil && msg.Chat != nil && strings.EqualFold(msg.Chat.Type, "private") && s.consumeTelegramPairing(msg.Text) {
		return s.pairTelegramChat(ctx, msg.Chat.ID)
	}
	chatID := ""
	if s.telegramStore != nil {
		chatID = s.telegramStore.Get().ChatID
	}
	if !telegram.FromConfiguredChat(u.Update, chatID) {
		log.Printf("telegram: ignoring update %d from outside the configured chat", u.UpdateID)
		return nil
	}
	if telegram.OwnerOf(u.Update) == telegram.OwnerFiat {
		return s.forwardTelegramUpdateToFiat(ctx, u.Raw)
	}
	if s.telegramRelay != nil {
		s.telegramRelay.HandleUpdate(ctx, u.Update)
	}
	return nil
}

func (s *Server) forwardTelegramUpdateToFiat(ctx context.Context, raw []byte) error {
	if s.telegramFiatWebhookURL == "" {
		return fmt.Errorf("fiat-controller telegram webhook not configured")
	}
	secret := telegram.WebhookSecret()
	if secret == "" {
		return fmt.Errorf("TELEGRAM_WEBHOOK_SECRET is not set; fiat-controller would reject the forwarded update")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.telegramFiatWebhookURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(telegramSecretHeader, secret)
	resp, err := s.telegramForwardClient.Do(req)
	if err != nil {
		return fmt.Errorf("forward to fiat-controller: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("forward to fiat-controller: status %d", resp.StatusCode)
	}
	return nil
}

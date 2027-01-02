package bisq2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// chatMessageJSON mirrors BisqEasyOpenTradeMessageDto from Bisq 2 v2.1.15.
func chatMessageJSON(sender, text, statement string, date int64) string {
	return fmt.Sprintf(`{"tradeId":"trade-1","messageId":"m-%d","channelId":"chan-1",
		"senderUserProfile":{"nickName":"x","userName":%q,"statement":%q},
		"text":%q,"citation":null,"date":%d,"chatMessageType":"TEXT","chatMessageReactions":[]}`,
		date, sender, statement, text, date)
}

func wsMessage(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// daemon answers each subscription like Bisq 2, then sends the live events.
func daemon(t *testing.T, snapshots map[string]string, events ...[]byte) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/websocket" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		for range wsSubscriptions {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var sub subscriptionRequest
			if err := json.Unmarshal(raw, &sub); err != nil {
				t.Error(err)
				return
			}
			payload := snapshots[sub.Topic]
			if payload == "" {
				payload = "[]"
			}
			if err := conn.Write(r.Context(), websocket.MessageText, wsMessage(t, map[string]any{
				"type": "SubscriptionResponse", "requestId": sub.RequestID, "payload": payload, "errorMessage": nil,
			})); err != nil {
				return
			}
		}
		for _, event := range events {
			if err := conn.Write(r.Context(), websocket.MessageText, event); err != nil {
				return
			}
		}
		_, _, _ = conn.Read(r.Context()) // hold the connection until the client leaves
	}))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "", srv.Client())
	t.Cleanup(c.Close)
	return c
}

func waitForMessages(t *testing.T, c *Client, want int) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		msgs, err := c.GetChatMessages(ctx, "trade-1")
		if err != nil {
			t.Fatal(err)
		}
		texts := make([]string, 0, len(msgs))
		for _, m := range msgs {
			texts = append(texts, m.Sender+": "+m.Text)
		}
		if len(texts) >= want {
			return texts
		}
		select {
		case <-ctx.Done():
			t.Fatalf("got %d messages %v, want %d", len(texts), texts, want)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestLiveChatMessageArrives(t *testing.T) {
	t.Parallel()
	c := daemon(t,
		map[string]string{"TRADE_CHAT_MESSAGES": "[" + chatMessageJSON("seller", "hello", "", 1) + "]"},
		wsMessage(t, map[string]any{
			"type": "WebSocketEvent", "topic": "TRADE_CHAT_MESSAGES", "subscriberId": "s-1", "modificationType": "ADDED", "sequenceNumber": 1,
			"payload": "[" + chatMessageJSON("buyer", "I sent the money", "", 2) + "]",
		}))
	got := waitForMessages(t, c, 2)
	if len(got) != 2 || got[0] != "seller: hello" || got[1] != "buyer: I sent the money" {
		t.Fatalf("messages = %q", got)
	}
}

func TestLargeTradeHistoryKeepsConnection(t *testing.T) {
	t.Parallel()
	const count = 40
	profile := strings.Repeat("p", 2000)
	lines := make([]string, count)
	for i := range lines {
		lines[i] = chatMessageJSON("buyer", fmt.Sprintf("line %d", i), profile, int64(i+1))
	}
	c := daemon(t,
		map[string]string{"TRADE_CHAT_MESSAGES": "[" + strings.Join(lines, ",") + "]"},
		wsMessage(t, map[string]any{
			"type": "WebSocketEvent", "topic": "TRADE_PROPERTIES", "subscriberId": "s-3", "modificationType": "REPLACE", "sequenceNumber": 1,
			"payload": `[{"trade-1":{"bitcoinPaymentData":"bc1qdest"}}]`,
		}))
	waitForMessages(t, c, count)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if got, err := c.WaitForBitcoinPaymentData(ctx, "trade-1", 8*time.Second); err != nil || got != "bc1qdest" {
		t.Fatalf("payment data = %q, %v", got, err)
	}
}

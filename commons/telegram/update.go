package telegram

import (
	"strconv"
	"strings"
)

// Update is the minimal webhook/getUpdates payload shape consumed by relay and
// escalation handlers.
type Update struct {
	UpdateID      int64            `json:"update_id"`
	CallbackQuery *CallbackQuery   `json:"callback_query"`
	Message       *IncomingMessage `json:"message"`
}

// CallbackQuery is an inline-keyboard button press.
type CallbackQuery struct {
	ID      string           `json:"id"`
	From    *User            `json:"from"`
	Data    string           `json:"data"`
	Message *IncomingMessage `json:"message"`
}

// IncomingMessage is an operator text message (including replies).
type IncomingMessage struct {
	MessageID      int              `json:"message_id"`
	From           *User            `json:"from"`
	Text           string           `json:"text"`
	Chat           *Chat            `json:"chat"`
	ReplyToMessage *IncomingMessage `json:"reply_to_message"`
}

// User identifies the Telegram account behind a message or button press.
type User struct {
	ID int64 `json:"id"`
}

// Chat identifies the Telegram conversation that sent a message.
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// FromConfiguredChat reports whether u originates from the configured operator
// chat. A message must be posted in that chat; a button press must be on a
// message in that chat or come from that user (private chats share the id).
// An empty chatID matches nothing.
func FromConfiguredChat(u Update, chatID string) bool {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return false
	}
	matches := func(id int64) bool { return id != 0 && strconv.FormatInt(id, 10) == chatID }
	if cq := u.CallbackQuery; cq != nil {
		if cq.Message != nil && cq.Message.Chat != nil && matches(cq.Message.Chat.ID) {
			return true
		}
		return cq.From != nil && matches(cq.From.ID)
	}
	if msg := u.Message; msg != nil {
		return msg.Chat != nil && matches(msg.Chat.ID)
	}
	return false
}

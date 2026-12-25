package telegram

import "encoding/json"

// Update is the part of a Bot API update Baton reads.
type Update struct {
	UpdateID      int64     `json:"update_id"`
	Message       *Message  `json:"message"`
	EditedMessage *Message  `json:"edited_message"`
	CallbackQuery *Callback `json:"callback_query"`
}

// Message is a text message.
type Message struct {
	MessageID int64  `json:"message_id"`
	From      *User  `json:"from"`
	Chat      Chat   `json:"chat"`
	Text      string `json:"text"`
	// ReplyTo is the message this one answers.
	ReplyTo *Message `json:"reply_to_message,omitempty"`
	// ReplyMarkup is the message's inline keyboard (on a button press: the keyboard pressed).
	ReplyMarkup *Markup `json:"reply_markup,omitempty"`
	// ForwardOrigin is set on a forwarded message (ForwardDate on older API versions): its text was
	// written by someone else, so Baton does not act on it.
	ForwardOrigin json.RawMessage `json:"forward_origin,omitempty"`
	ForwardDate   int64           `json:"forward_date,omitempty"`
}

// Forwarded reports whether the message was forwarded from elsewhere.
func (m *Message) Forwarded() bool { return len(m.ForwardOrigin) > 0 || m.ForwardDate != 0 }

// Chat is where a message was written.
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// User is who wrote it.
type User struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

// Callback is a press of an inline button.
type Callback struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

// Button is one inline keyboard button: Data (at most 64 bytes) comes back on a press, URL opens a page.
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data,omitempty"`
	URL  string `json:"url,omitempty"`
}

// Markup is an inline keyboard, one slice per row.
type Markup struct {
	Rows [][]Button `json:"inline_keyboard"`
	// ForceReply asks for an answer to the message instead (no keyboard).
	ForceReply bool `json:"-"`
}

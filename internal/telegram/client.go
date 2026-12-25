package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"baton/internal/notify"
)

// API is the Bot API base URL.
const API = "https://api.telegram.org"

// Client calls the Bot API. The token is part of every request URL, so every error is scrubbed.
type Client struct {
	Token string
	// Base overrides the API base (tests).
	Base string
	HTTP *http.Client
	// Host is server.public_host: the only link target a message may keep.
	Host string
}

// APIError is a refusal by Telegram.
type APIError struct {
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string { return fmt.Sprintf("telegram: %d %s", e.Code, e.Description) }

func (c *Client) scrub(s string) string {
	if c.Token != "" {
		s = strings.ReplaceAll(s, c.Token, "***")
	}
	return s
}

// call posts a method with a JSON body and decodes result into out (nil = ignore).
func (c *Client) call(ctx context.Context, method string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	base := c.Base
	if base == "" {
		base = API
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+c.Token+"/"+method, bytes.NewReader(payload))
	if err != nil {
		return errors.New("telegram: bad request")
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" { // no connection, so nothing was sent
			return fmt.Errorf("%w: telegram %s: %s", ErrNotDelivered, method, c.scrub(err.Error()))
		}
		return fmt.Errorf("telegram %s: %s", method, c.scrub(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(b, &env); err != nil || !env.OK {
		code := env.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		desc := env.Description
		if desc == "" {
			desc = http.StatusText(resp.StatusCode)
		}
		return &APIError{Code: code, Description: c.scrub(desc), RetryAfter: env.Parameters.RetryAfter}
	}
	if out != nil {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("telegram %s: unreadable answer", method)
		}
	}
	return nil
}

// AllowedUpdates are the only kinds of update Baton asks for.
var AllowedUpdates = []string{"message", "edited_message", "callback_query"}

// GetUpdates long-polls: it returns when an update arrives or timeoutSec passed.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec+15)*time.Second)
	defer cancel()
	var out []Update
	err := c.call(ctx, "getUpdates", map[string]any{
		"offset": offset, "timeout": timeoutSec, "limit": 20, "allowed_updates": AllowedUpdates,
	}, &out)
	return out, err
}

func (c *Client) text(s string) string { return notify.Telegram{Host: c.Host}.Format("", s) }

// Send posts text (links other than the public host removed, at most 500 characters) with an
// optional inline keyboard and returns the message id.
func (c *Client) Send(ctx context.Context, chat int64, text string, m *Markup) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	t := c.text(text)
	if t == "" {
		return 0, errors.New("telegram: empty message")
	}
	body := map[string]any{"chat_id": chat, "text": t, "disable_web_page_preview": true}
	if m != nil && (len(m.Rows) > 0 || m.ForceReply) {
		body["reply_markup"] = m
	}
	var sent struct {
		MessageID int64 `json:"message_id"`
	}
	err := c.call(ctx, "sendMessage", body, &sent)
	return sent.MessageID, err
}

// AnswerCallback ends the spinner on a pressed button, with a short toast (may be empty).
func (c *Client) AnswerCallback(ctx context.Context, id, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body := map[string]any{"callback_query_id": id}
	if text != "" {
		r := []rune(text)
		if len(r) > 190 {
			text = string(r[:189]) + "…"
		}
		body["text"] = text
	}
	return c.call(ctx, "answerCallbackQuery", body, nil)
}

// Edit replaces the text and the keyboard of a message Baton sent (nil removes the keyboard). A message that
// already reads so is no error.
func (c *Client) Edit(ctx context.Context, chat, msg int64, text string, m *Markup) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	t := c.text(text)
	if t == "" {
		return errors.New("telegram: empty message")
	}
	if m == nil {
		m = &Markup{}
	}
	err := c.call(ctx, "editMessageText", map[string]any{"chat_id": chat, "message_id": msg, "text": t, "disable_web_page_preview": true, "reply_markup": m}, nil)
	var ae *APIError
	if errors.As(err, &ae) && strings.Contains(ae.Description, "message is not modified") {
		return nil
	}
	return err
}

// SetMarkup replaces the keyboard of a message (nil removes it).
func (c *Client) SetMarkup(ctx context.Context, chat, msg int64, m *Markup) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if m == nil {
		m = &Markup{Rows: [][]Button{}}
	}
	return c.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": chat, "message_id": msg, "reply_markup": m}, nil)
}

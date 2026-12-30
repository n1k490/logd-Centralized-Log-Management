package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var telegramAPI = "https://api.telegram.org/bot" // the tests have their own

type answer struct {
	OK          bool            `json:"ok"`
	Code        int             `json:"error_code"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
	Parameters  struct {
		Chat  int64 `json:"migrate_to_chat_id"` // a group has become a larger one and has a new number
		After int   `json:"retry_after"`        // seconds
	} `json:"parameters"`
}

// later is an error that says when to try again.
type later struct {
	error
	after time.Duration
}

func (t *Telegram) call(ctx context.Context, method string, body any) (a answer, err error) {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	tr := &http.Transport{DialContext: (&net.Dialer{Timeout: 15 * time.Second}).DialContext, TLSHandshakeTimeout: 15 * time.Second, DisableKeepAlives: true}
	if t.Proxy != "" {
		p, err := url.Parse(t.Proxy)
		if err != nil {
			return a, err
		}
		tr.Proxy = http.ProxyURL(p)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return a, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", telegramAPI+t.Token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return a, errors.New("the token is wrong") // the original error would show it
	}
	req.Header.Set("Content-Type", "application/json")
	r, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) { // the address has the token
			err = u.Err
		}
		return a, ended(ctx, err)
	}
	defer r.Body.Close()
	b, err = io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return a, ended(ctx, err)
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return a, fmt.Errorf("Telegram: HTTP %s", r.Status)
	}
	if !a.OK {
		err = fmt.Errorf("Telegram: %s", a.Description)
		if a.Parameters.After > 0 {
			err = later{err, time.Duration(a.Parameters.After) * time.Second}
		} else if a.Code == http.StatusBadRequest || a.Code == http.StatusForbidden { // no such chat, or the bot was removed from it
			err = final{err}
		}
	}
	return a, err
}

const longest = 4000 // characters that Telegram takes in one message, with some room

// send returns the new number of the chat if it has changed.
func (t *Telegram) send(ctx context.Context, chat, html string) (moved string, err error) {
	post := func(chat string) (answer, error) {
		return t.call(ctx, "sendMessage", map[string]any{"chat_id": chat, "text": html, "parse_mode": "HTML", "link_preview_options": map[string]bool{"is_disabled": true}})
	}
	a, err := post(chat)
	if err != nil && a.Parameters.Chat != 0 {
		moved = strconv.FormatInt(a.Parameters.Chat, 10)
		_, err = post(moved)
	}
	return moved, err
}

// Chat is a chat that the bot can write to.
type Chat struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Find returns the chats that have written to the bot lately.
func (t *Telegram) Find(ctx context.Context) ([]Chat, error) {
	a, err := t.call(ctx, "getUpdates", map[string]any{"timeout": 0})
	if err != nil {
		return nil, err
	}
	type chat struct {
		ID    int64  `json:"id"`
		Title string `json:"title"`
		First string `json:"first_name"`
		Last  string `json:"last_name"`
		User  string `json:"username"`
	}
	type message struct {
		Chat *chat `json:"chat"`
	}
	var list []struct {
		Message *message `json:"message"`
		Edited  *message `json:"edited_message"`
		Post    *message `json:"channel_post"`
		Member  *message `json:"my_chat_member"`
	}
	if err := json.Unmarshal(a.Result, &list); err != nil {
		return nil, err
	}
	out := []Chat{}
	seen := map[int64]bool{}
	for i := len(list) - 1; i >= 0; i-- { // the last ones first
		for _, m := range []*message{list[i].Message, list[i].Edited, list[i].Post, list[i].Member} {
			if m == nil || m.Chat == nil || seen[m.Chat.ID] {
				continue
			}
			c := m.Chat
			seen[c.ID] = true
			name := c.Title
			if name == "" {
				name = strings.TrimSpace(c.First + " " + c.Last)
			}
			if name == "" {
				name = c.User
			}
			out = append(out, Chat{strconv.FormatInt(c.ID, 10), name})
		}
	}
	return out, nil
}

// Package slack is the part of Slack's Web API the code uses:
// chat.postMessage (captured to the outbox) and conversations.list.
package slack

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// Channel is a channel conversations.list reports.
type Channel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// API serves /_slack/api/<method>.
type API struct {
	Outbox *outbox.Store

	mu       sync.Mutex
	channels map[string]Channel // by id
	seq      atomic.Int64
}

// New returns a Slack fake that knows the configured channels.
func New(store *outbox.Store, channels []Channel) *API {
	a := &API{Outbox: store, channels: map[string]Channel{}}
	for _, c := range channels {
		if c.ID == "" {
			c.ID = channelID(c.Name)
		}
		a.channels[c.ID] = c
	}
	// Channels the code posted to before a restart.
	for _, it := range store.List(outbox.Slack, 0) {
		if id, name := it.Meta["channelId"], it.Meta["channel"]; id != "" && name != "" {
			a.channels[id] = Channel{ID: id, Name: name}
		}
	}
	return a
}

// channelID gives a channel name a stable, Slack-shaped id.
func channelID(name string) string {
	sum := sha1.Sum([]byte(name))
	return "C" + strings.ToUpper(hex.EncodeToString(sum[:]))[:10]
}

func looksLikeID(s string) bool {
	if len(s) < 9 || !strings.ContainsAny(s[:1], "CGD") {
		return false
	}
	return strings.ToUpper(s) == s
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/_slack"), "/api/")
	params, err := readParams(r)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_form_data"})
		return
	}
	switch method {
	case "chat.postMessage":
		a.postMessage(w, params)
	case "conversations.list":
		a.mu.Lock()
		list := make([]map[string]any, 0, len(a.channels))
		for _, c := range a.channels {
			list = append(list, map[string]any{"id": c.ID, "name": c.Name, "is_channel": true, "is_private": false, "is_member": true, "is_archived": false})
		}
		a.mu.Unlock()
		sort.Slice(list, func(i, j int) bool { return list[i]["name"].(string) < list[j]["name"].(string) })
		writeJSON(w, map[string]any{"ok": true, "channels": list, "response_metadata": map[string]string{"next_cursor": ""}})
	case "auth.test":
		writeJSON(w, map[string]any{"ok": true, "url": "https://localaws.slack.com/", "team": "localaws", "user": "localaws-bot", "team_id": "T0LOCALAWS", "user_id": "U0LOCALAWS", "bot_id": "B0LOCALAWS"})
	default:
		writeJSON(w, map[string]any{"ok": false, "error": "unknown_method", "localaws": "only chat.postMessage, conversations.list and auth.test are emulated"})
	}
}

func (a *API) postMessage(w http.ResponseWriter, params map[string]any) {
	channel, _ := params["channel"].(string)
	if channel == "" {
		writeJSON(w, map[string]any{"ok": false, "error": "channel_not_found"})
		return
	}
	channel = strings.TrimPrefix(channel, "#")
	a.mu.Lock()
	resolved, ok := a.channels[channel]
	if !ok {
		for _, c := range a.channels {
			if c.Name == channel {
				resolved, ok = c, true
				break
			}
		}
	}
	if !ok {
		// Slack would answer channel_not_found for a channel the bot is not
		// in; locally any channel is accepted so a message is never lost.
		name := channel
		if looksLikeID(channel) {
			name = strings.ToLower(channel)
		}
		resolved = Channel{ID: channel, Name: name}
		if !looksLikeID(channel) {
			resolved.ID = channelID(channel)
		}
		a.channels[resolved.ID] = resolved
	}
	a.mu.Unlock()

	ts := fmt.Sprintf("%d.%06d", time.Now().Unix(), a.seq.Add(1)%1000000)
	text, _ := params["text"].(string)
	message := map[string]any{"channel": resolved.ID, "text": text}
	for _, key := range []string{"blocks", "attachments"} {
		if v, ok := params[key]; ok {
			message[key] = decodeJSONString(v)
		}
	}
	for _, key := range []string{"thread_ts", "username", "icon_emoji", "icon_url", "mrkdwn", "unfurl_links"} {
		if v, ok := params[key]; ok {
			message[key] = v
		}
	}
	payload, _ := json.Marshal(message)
	summary := text
	if summary == "" {
		summary = firstBlockText(message["blocks"])
	}
	a.Outbox.Add(outbox.Item{
		Kind:    outbox.Slack,
		From:    "localaws-bot",
		To:      []string{"#" + resolved.Name},
		Subject: truncate(summary, 140),
		Meta:    map[string]string{"channel": resolved.Name, "channelId": resolved.ID, "ts": ts},
		Payload: payload,
	})
	logx.Printf("slack", "caught message to #%s: %s", resolved.Name, truncate(strings.ReplaceAll(summary, "\n", " "), 100))
	writeJSON(w, map[string]any{
		"ok":      true,
		"channel": resolved.ID,
		"ts":      ts,
		"message": map[string]any{"type": "message", "text": text, "bot_id": "B0LOCALAWS", "ts": ts},
	})
}

// readParams accepts both encodings the Web API takes: form fields (the
// SDK's default, with blocks as a JSON string) and a JSON body.
func readParams(r *http.Request) (map[string]any, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 10*1024*1024))
	if err != nil {
		return nil, err
	}
	params := map[string]any{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if len(body) > 0 {
			err = json.Unmarshal(body, &params)
		}
		return params, err
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	for k := range values {
		params[k] = values.Get(k)
	}
	for k := range r.URL.Query() {
		if _, ok := params[k]; !ok {
			params[k] = r.URL.Query().Get(k)
		}
	}
	return params, nil
}

func decodeJSONString(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	var decoded any
	if json.Unmarshal([]byte(s), &decoded) == nil {
		return decoded
	}
	return s
}

// firstBlockText digs the first section's text out of Block Kit blocks.
func firstBlockText(blocks any) string {
	list, _ := blocks.([]any)
	for _, b := range list {
		block, _ := b.(map[string]any)
		if t, ok := block["text"].(map[string]any); ok {
			if s, ok := t["text"].(string); ok && s != "" {
				return s
			}
		}
	}
	return "(blocks)"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

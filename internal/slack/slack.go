// Package slack is the part of Slack's Web API the code uses:
// chat.postMessage and file uploads (captured to the outbox), and
// conversations.list.
package slack

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// Channel is a channel conversations.list reports.
type Channel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// NotMember makes posting answer not_in_channel, as Slack does when the
	// bot has not been added to the channel.
	NotMember bool `json:"-"`
	// Archived makes posting answer is_archived.
	Archived bool `json:"-"`
}

// API serves /_slack/api/<method> and the file upload URLs it hands out.
type API struct {
	Outbox *outbox.Store
	// Strict answers channel_not_found for channels it does not know,
	// instead of adding them.
	Strict bool

	mu       sync.Mutex
	channels map[string]Channel // by id
	uploads  map[string]*upload // by file id
	seq      atomic.Int64
}

type upload struct {
	filename string
	data     []byte
	uploaded bool
	created  time.Time
}

// uploadLifetime is how long a file from files.getUploadURLExternal waits
// for files.completeUploadExternal before it is dropped. Slack does not
// document its own; this keeps abandoned uploads from piling up.
const uploadLifetime = time.Hour

// New returns a Slack fake that knows the configured channels.
func New(store *outbox.Store, channels []Channel, strict bool) *API {
	a := &API{Outbox: store, Strict: strict, channels: map[string]Channel{}, uploads: map[string]*upload{}}
	for _, c := range channels {
		if c.ID == "" {
			c.ID = channelID(c.Name)
		}
		a.channels[c.ID] = c
	}
	if strict {
		return a // strict knows only the configured channels
	}
	// Channels the code posted to before a restart, unless configured: a
	// configured channel keeps its flags, whether matched by id or by name.
	for _, it := range store.List(outbox.Slack, 0) {
		id, name := it.Meta["channelId"], it.Meta["channel"]
		if id == "" || name == "" {
			continue
		}
		if _, known := a.channels[id]; known || a.namedLocked(name) {
			continue
		}
		a.channels[id] = Channel{ID: id, Name: name}
	}
	return a
}

func (a *API) namedLocked(name string) bool {
	for _, c := range a.channels {
		if c.Name == name {
			return true
		}
	}
	return false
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
	if id, ok := strings.CutPrefix(r.URL.Path, "/_slack/upload/"); ok {
		a.receiveUpload(w, r, id)
		return
	}
	method := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/_slack"), "/api/")
	params, err := readParams(r)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_form_data"})
		return
	}
	switch method {
	case "chat.postMessage":
		a.postMessage(w, params)
	case "files.getUploadURLExternal":
		a.getUploadURL(w, r, params)
	case "files.completeUploadExternal":
		a.completeUpload(w, params)
	case "conversations.list":
		a.listConversations(w, params)
	case "auth.test":
		writeJSON(w, map[string]any{"ok": true, "url": "https://localaws.slack.com/", "team": "localaws", "user": "localaws-bot", "team_id": "T0LOCALAWS", "user_id": "U0LOCALAWS", "bot_id": "B0LOCALAWS"})
	default:
		writeJSON(w, map[string]any{"ok": false, "error": "unknown_method", "localaws": "only chat.postMessage, files.getUploadURLExternal, files.completeUploadExternal, conversations.list and auth.test are emulated"})
	}
}

// resolveChannel finds the channel a name or id refers to. Outside strict
// mode an unknown channel is added, so a message is never lost; Slack would
// answer channel_not_found. It returns the Slack error, if any.
func (a *API) resolveChannel(channel string) (Channel, string) {
	channel = strings.TrimPrefix(channel, "#")
	if channel == "" {
		return Channel{}, "channel_not_found"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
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
		if a.Strict {
			return Channel{}, "channel_not_found"
		}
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
	if resolved.Archived {
		return Channel{}, "is_archived"
	}
	if resolved.NotMember {
		return Channel{}, "not_in_channel"
	}
	return resolved, ""
}

// listConversations pages through the channels as conversations.list does:
// 100 a page unless limit says otherwise, and exclude_archived applied after
// the page is taken, so a page can come back short.
func (a *API) listConversations(w http.ResponseWriter, params map[string]any) {
	limit := 100
	if raw := param(params, "limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeJSON(w, map[string]any{"ok": false, "error": "invalid_limit"})
			return
		}
		limit = min(n, 1000)
	}
	offset := 0
	if cursor := param(params, "cursor"); cursor != "" {
		decoded, _ := base64.StdEncoding.DecodeString(cursor)
		n, err := strconv.Atoi(strings.TrimPrefix(string(decoded), "offset:"))
		if err != nil || n < 0 || !strings.HasPrefix(string(decoded), "offset:") {
			writeJSON(w, map[string]any{"ok": false, "error": "invalid_cursor"})
			return
		}
		offset = n
	}
	all := a.channelList()
	if offset > len(all) { // a cursor never points past the end
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_cursor"})
		return
	}
	end, next := offset+min(limit, len(all)-offset), ""
	if end < len(all) {
		next = base64.StdEncoding.EncodeToString([]byte("offset:" + strconv.Itoa(end)))
	}
	excludeArchived := param(params, "exclude_archived") == "true" || param(params, "exclude_archived") == "1"
	list := []map[string]any{}
	for _, c := range all[offset:end] {
		if excludeArchived && c.Archived {
			continue
		}
		list = append(list, map[string]any{
			"id": c.ID, "name": c.Name, "name_normalized": c.Name,
			"is_channel": true, "is_group": false, "is_im": false, "is_mpim": false, "is_private": false,
			"is_general": c.Name == "general", "is_archived": c.Archived, "is_member": !c.NotMember,
			"is_shared": false, "is_ext_shared": false, "is_org_shared": false,
		})
	}
	writeJSON(w, map[string]any{"ok": true, "channels": list, "response_metadata": map[string]string{"next_cursor": next}})
}

// channelList is every channel, by name.
func (a *API) channelList() []Channel {
	a.mu.Lock()
	defer a.mu.Unlock()
	all := make([]Channel, 0, len(a.channels))
	for _, c := range a.channels {
		all = append(all, c)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	return all
}

func (a *API) postMessage(w http.ResponseWriter, params map[string]any) {
	channel, _ := params["channel"].(string)
	text, _ := params["text"].(string)
	hasBlocks, hasAttachments := params["blocks"] != nil, params["attachments"] != nil
	blocks, blocksOK := decodeJSONString(params["blocks"]).([]any)
	if hasBlocks && !blocksOK {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_blocks_format"})
		return
	}
	if problems := checkBlocks(blocks); len(problems) > 0 {
		messages := make([]string, len(problems))
		for i, p := range problems {
			messages[i] = "[ERROR] " + p
		}
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_blocks", "errors": problems, "response_metadata": map[string]any{"messages": messages}})
		return
	}
	if attachments, _ := decodeJSONString(params["attachments"]).([]any); len(attachments) > maxAttachments {
		writeJSON(w, map[string]any{"ok": false, "error": "too_many_attachments"})
		return
	}
	if text == "" && !hasBlocks && !hasAttachments {
		writeJSON(w, map[string]any{"ok": false, "error": "no_text"})
		return
	}
	// Slack truncates rather than refuses a long text.
	if runes := []rune(text); len(runes) > maxTextLength {
		text = string(runes[:maxTextLength])
	}
	resolved, slackErr := a.resolveChannel(channel)
	if slackErr != "" {
		writeJSON(w, map[string]any{"ok": false, "error": slackErr})
		return
	}

	ts := fmt.Sprintf("%d.%06d", time.Now().Unix(), a.seq.Add(1)%1000000)
	message := map[string]any{"channel": resolved.ID, "text": text}
	reply := map[string]any{"type": "message", "text": text, "bot_id": "B0LOCALAWS", "ts": ts}
	for _, key := range []string{"blocks", "attachments"} {
		if v := params[key]; v != nil {
			message[key] = decodeJSONString(v)
			reply[key] = message[key]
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
	writeJSON(w, map[string]any{"ok": true, "channel": resolved.ID, "ts": ts, "message": reply})
}

// Slack's limits on what chat.postMessage accepts
// (https://docs.slack.dev/reference/methods/chat.postMessage) and on Block
// Kit blocks (https://docs.slack.dev/reference/block-kit/blocks).
const (
	maxTextLength       = 40000
	maxAttachments      = 100
	maxBlocks           = 50
	maxBlockIDLength    = 255
	maxTextObjectLength = 3000
	maxHeaderTextLength = 150
	maxSectionFields    = 10
	maxFieldTextLength  = 2000
	maxContextElements  = 10
)

// checkBlocks returns what Slack would reject in Block Kit blocks, in its
// "message [json-pointer:...]" form. Slack documents the limits but not
// these messages.
func checkBlocks(list []any) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if len(list) > maxBlocks {
		add("no more than %d items allowed [json-pointer:/blocks]", maxBlocks)
	}
	for i, b := range list {
		block, _ := b.(map[string]any)
		at := fmt.Sprintf("/blocks/%d", i)
		if id, _ := block["block_id"].(string); utf8.RuneCountInString(id) > maxBlockIDLength {
			add("must be less than %d characters [json-pointer:%s/block_id]", maxBlockIDLength+1, at)
		}
		switch block["type"] {
		case "section":
			text, hasText := block["text"].(map[string]any)
			fields, hasFields := block["fields"].([]any)
			switch {
			case !hasText && !hasFields:
				add("missing required field: text [json-pointer:%s]", at)
			case hasText && (text["text"] != "" || !hasFields):
				problems = append(problems, checkText(text, maxTextObjectLength, at+"/text")...)
			}
			if len(fields) > maxSectionFields {
				add("no more than %d items allowed [json-pointer:%s/fields]", maxSectionFields, at)
			}
			for j, f := range fields {
				field, _ := f.(map[string]any)
				problems = append(problems, checkText(field, maxFieldTextLength, fmt.Sprintf("%s/fields/%d", at, j))...)
			}
		case "header":
			text, ok := block["text"].(map[string]any)
			switch {
			case !ok:
				add("missing required field: text [json-pointer:%s]", at)
			case text["type"] != "plain_text":
				add("must be a valid enum value [json-pointer:%s/text/type]", at)
			default:
				problems = append(problems, checkText(text, maxHeaderTextLength, at+"/text")...)
			}
		case "context":
			elements, _ := block["elements"].([]any)
			if len(elements) == 0 {
				add("missing required field: elements [json-pointer:%s]", at)
			}
			if len(elements) > maxContextElements {
				add("no more than %d items allowed [json-pointer:%s/elements]", maxContextElements, at)
			}
			for j, e := range elements {
				if element, _ := e.(map[string]any); element["type"] == "plain_text" || element["type"] == "mrkdwn" {
					problems = append(problems, checkText(element, maxTextObjectLength, fmt.Sprintf("%s/elements/%d", at, j))...)
				}
			}
		}
	}
	return problems
}

// checkText checks a text object's length: at least one character, at most
// max.
func checkText(text map[string]any, max int, at string) []string {
	value, _ := text["text"].(string)
	switch n := utf8.RuneCountInString(value); {
	case n == 0:
		return []string{fmt.Sprintf("must be more than 0 characters [json-pointer:%s/text]", at)}
	case n > max:
		return []string{fmt.Sprintf("must be less than %d characters [json-pointer:%s/text]", max+1, at)}
	}
	return nil
}

// getUploadURL is step 1 of files.uploadV2: a URL for the file's bytes.
func (a *API) getUploadURL(w http.ResponseWriter, r *http.Request, params map[string]any) {
	// Both are required (the SDK's filesUploadV2 always sends length).
	filename, _ := params["filename"].(string)
	length, err := strconv.Atoi(param(params, "length"))
	if filename == "" || err != nil || length < 0 {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_arguments"})
		return
	}
	id := a.newUpload(filename)
	writeJSON(w, map[string]any{"ok": true, "upload_url": "http://" + r.Host + "/_slack/upload/" + id, "file_id": id})
}

func (a *API) newUpload(filename string) string {
	id := fmt.Sprintf("F0LOCAL%06d", a.seq.Add(1)%1000000)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expireUploadsLocked(time.Now())
	a.uploads[id] = &upload{filename: filename, created: time.Now()}
	return id
}

func (a *API) expireUploadsLocked(now time.Time) {
	for id, up := range a.uploads {
		if now.Sub(up.created) > uploadLifetime {
			delete(a.uploads, id)
		}
	}
}

// receiveUpload is step 2: the bytes, posted to the URL from step 1.
func (a *API) receiveUpload(w http.ResponseWriter, r *http.Request, id string) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 50*1024*1024))
	if err != nil || !a.storeUpload(id, fileContent(r.Header.Get("Content-Type"), data)) {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	fmt.Fprintf(w, "OK - %d", len(data))
}

func (a *API) storeUpload(id string, data []byte) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expireUploadsLocked(time.Now())
	up, ok := a.uploads[id]
	if ok {
		up.data, up.uploaded = data, true
	}
	return ok
}

// fileContent takes the file out of a multipart body (the SDK sends one
// part, named "body"); any other body is the file itself.
func fileContent(contentType string, body []byte) []byte {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		return body
	}
	part, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).NextPart()
	if err != nil {
		return body
	}
	content, err := io.ReadAll(part)
	if err != nil {
		return body
	}
	return content
}

// fileRef is one entry of files.completeUploadExternal's files.
type fileRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// completeUpload is step 3: share the uploaded files in a channel, which is
// what lands in the outbox.
func (a *API) completeUpload(w http.ResponseWriter, params map[string]any) {
	var files []fileRef
	if raw, ok := decodeJSONString(params["files"]).([]any); ok {
		encoded, _ := json.Marshal(raw)
		_ = json.Unmarshal(encoded, &files)
	}
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f.ID] { // each file is shared once
			writeJSON(w, map[string]any{"ok": false, "error": "invalid_arguments"})
			return
		}
		seen[f.ID] = true
	}
	if len(files) == 0 {
		writeJSON(w, map[string]any{"ok": false, "error": "invalid_arguments"})
		return
	}
	channelID, _ := params["channel_id"].(string)
	if channelID == "" {
		channelID, _ = params["channels"].(string)
	}
	var resolved Channel
	if channelID != "" {
		var slackErr string
		if resolved, slackErr = a.resolveChannel(channelID); slackErr != "" {
			writeJSON(w, map[string]any{"ok": false, "error": slackErr})
			return
		}
	}
	out, ok := a.takeUploads(files)
	if !ok {
		writeJSON(w, map[string]any{"ok": false, "error": "file_not_found"})
		return
	}
	answer := make([]map[string]string, len(out))
	titles := make([]string, len(out))
	for i, f := range out {
		answer[i] = map[string]string{"id": f.ID, "title": f.Title}
		titles[i] = f.Title
		if titles[i] == "" {
			titles[i] = f.Filename
		}
	}
	if channelID == "" {
		// Uploaded but not shared anywhere: Slack keeps it private.
		writeJSON(w, map[string]any{"ok": true, "files": answer})
		return
	}
	comment, _ := params["initial_comment"].(string)
	payload, _ := json.Marshal(map[string]any{"channel": resolved.ID, "initial_comment": comment, "thread_ts": params["thread_ts"], "files": out})
	a.Outbox.Add(outbox.Item{
		Kind:    outbox.Slack,
		From:    "localaws-bot",
		To:      []string{"#" + resolved.Name},
		Subject: truncate("file: "+strings.Join(titles, ", "), 140),
		Meta:    map[string]string{"channel": resolved.Name, "channelId": resolved.ID, "files": strings.Join(titles, ", ")},
		Payload: payload,
	})
	logx.Printf("slack", "caught file upload to #%s: %s", resolved.Name, strings.Join(titles, ", "))
	writeJSON(w, map[string]any{"ok": true, "files": answer})
}

type sharedFile struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Filename string `json:"filename"`
	Size     int    `json:"size"`
	Content  string `json:"content,omitempty"`
}

// takeUploads removes the uploaded files, all or none: false when one was
// never uploaded or has expired.
func (a *API) takeUploads(files []fileRef) ([]sharedFile, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expireUploadsLocked(time.Now())
	for _, f := range files {
		if up, ok := a.uploads[f.ID]; !ok || !up.uploaded {
			return nil, false
		}
	}
	out := make([]sharedFile, 0, len(files))
	for _, f := range files {
		up := a.uploads[f.ID]
		entry := sharedFile{ID: f.ID, Title: f.Title, Filename: up.filename, Size: len(up.data)}
		if utf8.Valid(up.data) && len(up.data) <= 256*1024 {
			entry.Content = string(up.data)
		}
		out = append(out, entry)
		delete(a.uploads, f.ID)
	}
	return out, true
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

// param is a scalar argument as text, from either encoding.
func param(params map[string]any, key string) string {
	switch v := params[key].(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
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

// truncate keeps the first n characters, never splitting one.
func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

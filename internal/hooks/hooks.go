// Package hooks is a catch-all for outbound webhooks (Zapier, Mailmodo, any
// URL pointed at /_hooks/<name>/...): it records each request in the outbox
// and answers with a configurable status, so failure handling can be tested.
package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// Response is what a hook answers.
type Response struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
}

// CheckStatus reports whether a hook may answer status (0 means the
// default). A 1xx is informational, never a final answer.
func CheckStatus(status int) error {
	if status != 0 && (status < 200 || status > 599) {
		return fmt.Errorf("status %d must be 200-599", status)
	}
	return nil
}

// API serves /_hooks/<name>/<path>.
type API struct {
	Outbox *outbox.Store

	mu sync.Mutex
	// configured comes from localaws.json; overrides are set at runtime
	// (`hooks respond`), persisted, and win over it.
	configured map[string]Response
	overrides  map[string]Response
	OnChange   func()
}

// New returns a catcher with configured responses (by hook name). A
// response with a body and no status answers 200 with that body.
func New(store *outbox.Store, responses map[string]Response) *API {
	a := &API{Outbox: store, configured: map[string]Response{}, overrides: map[string]Response{}}
	for name, r := range responses {
		if r.Status == 0 && len(r.Body) == 0 {
			continue
		}
		if r.Status == 0 {
			r.Status = http.StatusOK
		}
		a.configured[name] = r
	}
	return a
}

func defaultBody() json.RawMessage {
	id := outbox.NewID(8)
	return json.RawMessage(`{"status":"success","success":true,"id":"` + id + `","request_id":"` + id + `","attempt":"` + id + `"}`)
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/_hooks/")
	name, path, _ := strings.Cut(rest, "/")
	if name == "" {
		http.Error(w, "hook name required: /_hooks/<name>/...", http.StatusNotFound)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 10*1024*1024))
	payload := json.RawMessage(body)
	if !json.Valid(body) {
		encoded, _ := json.Marshal(string(body))
		payload = encoded
	}
	resp := a.Response(name)
	a.Outbox.Add(outbox.Item{
		Kind:    outbox.Webhook,
		From:    r.Method,
		To:      []string{name},
		Subject: "/" + path,
		Meta: map[string]string{
			"hook":        name,
			"method":      r.Method,
			"path":        "/" + path,
			"query":       r.URL.RawQuery,
			"contentType": r.Header.Get("Content-Type"),
			"status":      strconv.Itoa(resp.Status),
		},
		Payload: payload,
	})
	logx.Printf("hooks", "caught %s %s/%s → answered %d", r.Method, name, path, resp.Status)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.Status)
	if len(resp.Body) > 0 {
		_, _ = w.Write(resp.Body)
	} else {
		_, _ = w.Write(defaultBody())
	}
}

// Response returns what a hook currently answers (200 by default).
func (a *API) Response(name string) Response {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.overrides[name]; ok {
		return r
	}
	if r, ok := a.configured[name]; ok {
		return r
	}
	return Response{Status: http.StatusOK}
}

// SetResponse changes what a hook answers; status 0 restores the
// configured answer (or the default).
func (a *API) SetResponse(name string, r Response) error {
	if err := CheckStatus(r.Status); err != nil {
		return err
	}
	a.mu.Lock()
	if r.Status == 0 || same(r, a.configured[name]) {
		delete(a.overrides, name)
	} else {
		a.overrides[name] = r
	}
	a.mu.Unlock()
	if a.OnChange != nil {
		a.OnChange()
	}
	return nil
}

// same compares responses, ignoring how the body JSON is spaced.
func same(x, y Response) bool {
	if x.Status != y.Status {
		return false
	}
	var bx, by bytes.Buffer
	if json.Compact(&bx, x.Body) != nil || json.Compact(&by, y.Body) != nil {
		return bytes.Equal(x.Body, y.Body)
	}
	return bytes.Equal(bx.Bytes(), by.Bytes())
}

// Responses lists what each hook with a configured or set answer answers.
func (a *API) Responses() map[string]Response {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]Response{}
	for k, v := range a.configured {
		out[k] = v
	}
	for k, v := range a.overrides {
		out[k] = v
	}
	return out
}

// Names lists hooks that have a response set or have been called.
func (a *API) Names() []string {
	seen := map[string]bool{}
	for name := range a.Responses() {
		seen[name] = true
	}
	for _, it := range a.Outbox.List(outbox.Webhook, 0) {
		// Webhooks localaws sent (Nylas notifications) are kept as this kind
		// too, without a hook.
		if name := it.Meta["hook"]; name != "" {
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Snapshot persists runtime response overrides (only those).
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]Response{}
	for k, v := range a.overrides {
		out[k] = v
	}
	return out
}

// Restore applies overrides saved by Snapshot over the configured
// responses. An entry equal to the configured answer is dropped: snapshots
// from before overrides were kept apart hold the configured ones too.
func (a *API) Restore(raw []byte) error {
	var saved map[string]Response
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	a.mu.Lock()
	for k, v := range saved {
		if v.Status == 0 || CheckStatus(v.Status) != nil || same(v, a.configured[k]) {
			continue
		}
		a.overrides[k] = v
	}
	a.mu.Unlock()
	return nil
}

// Reset clears overrides; the configured responses stay.
func (a *API) Reset() {
	a.mu.Lock()
	a.overrides = map[string]Response{}
	a.mu.Unlock()
	if a.OnChange != nil {
		a.OnChange()
	}
}

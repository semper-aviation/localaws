// Package hooks is a catch-all for outbound webhooks (Zapier, Mailmodo, any
// URL pointed at /_hooks/<name>/...): it records each request in the outbox
// and answers with a configurable status, so failure handling can be tested.
package hooks

import (
	"encoding/json"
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

// API serves /_hooks/<name>/<path>.
type API struct {
	Outbox *outbox.Store

	mu        sync.Mutex
	responses map[string]Response
	OnChange  func()
}

// New returns a catcher with configured responses (by hook name).
func New(store *outbox.Store, responses map[string]Response) *API {
	a := &API{Outbox: store, responses: map[string]Response{}}
	for name, r := range responses {
		a.responses[name] = r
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
	if r, ok := a.responses[name]; ok && r.Status != 0 {
		return r
	}
	return Response{Status: http.StatusOK}
}

// SetResponse changes what a hook answers; status 0 restores the default.
func (a *API) SetResponse(name string, r Response) {
	a.mu.Lock()
	if r.Status == 0 {
		delete(a.responses, name)
	} else {
		a.responses[name] = r
	}
	a.mu.Unlock()
	if a.OnChange != nil {
		a.OnChange()
	}
}

// Responses lists configured responses.
func (a *API) Responses() map[string]Response {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]Response{}
	for k, v := range a.responses {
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
		seen[it.Meta["hook"]] = true
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Snapshot persists runtime response overrides.
func (a *API) Snapshot() any { return a.Responses() }

// Restore loads overrides saved by Snapshot.
func (a *API) Restore(raw []byte) error {
	var saved map[string]Response
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	a.mu.Lock()
	for k, v := range saved {
		a.responses[k] = v
	}
	a.mu.Unlock()
	return nil
}

// Reset clears overrides.
func (a *API) Reset() {
	a.mu.Lock()
	a.responses = map[string]Response{}
	a.mu.Unlock()
	if a.OnChange != nil {
		a.OnChange()
	}
}

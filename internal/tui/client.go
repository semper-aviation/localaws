package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// pollTimeout bounds the reads made every second, so a wedged server
	// shows as unreachable instead of freezing the lists.
	pollTimeout = 3 * time.Second
	// actionTimeout bounds calls that run a function synchronously (invoke,
	// replay, run a schedule, send a webhook): a function may run for up to
	// 15 minutes.
	actionTimeout = 16 * time.Minute
)

// client talks to a running localaws server's JSON API.
type client struct {
	base string
	http *http.Client
	// dataDir is where this config keeps its state ("" skips the check).
	dataDir string
}

// foreign reports whether st is another checkout's server: one that keeps
// its state somewhere other than this config's data directory.
func (c *client) foreign(st *serverStatus) bool {
	return c.dataDir != "" && st != nil && st.DataDir != "" && !samePath(st.DataDir, c.dataDir)
}

// checkOwner refuses to change another checkout's server. When the status
// cannot be read the action goes ahead and reports the error itself.
func (c *client) checkOwner() error {
	if c.dataDir == "" {
		return nil
	}
	st, err := c.status()
	if err != nil || !c.foreign(st) {
		return nil
	}
	return fmt.Errorf("not changing the localaws at %s: it belongs to another checkout (its state is in %s)", c.base, st.DataDir)
}

// samePath compares two directories, following symlinks.
func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

func newClient(base string) *client {
	return &client{base: strings.TrimRight(base, "/"), http: &http.Client{}}
}

// call is the one HTTP helper: it sends body (when not nil) as JSON and
// decodes a 2xx answer into out (when not nil).
func (c *client) call(method, path string, body, out any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/_localaws/api"+path, reader)
	if err != nil {
		return err
	}
	if body != nil || method == http.MethodPost { // the server refuses a POST without it
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		// url.Error repeats the method and URL, which the header already shows.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return urlErr.Err
		}
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var answer struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &answer) == nil && answer.Error != "" {
			return errors.New(answer.Error)
		}
		return fmt.Errorf("%s %s: %s", method, path, res.Status)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	return nil
}

func (c *client) status() (*serverStatus, error) {
	var out serverStatus
	if err := c.call(http.MethodGet, "/status", nil, &out, pollTimeout); err != nil {
		return nil, err
	}
	return &out, nil
}

// invocations lists the newest invocations, of one function or of all ("").
func (c *client) invocations(function string, limit int) ([]invocation, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if function != "" {
		q.Set("function", function)
	}
	var out []invocation
	err := c.call(http.MethodGet, "/invocations?"+q.Encode(), nil, &out, pollTimeout)
	return out, err
}

// invocation returns one invocation with its logs.
func (c *client) invocation(id string) (invocation, error) {
	var out invocation
	err := c.call(http.MethodGet, "/invocations/"+url.PathEscape(id), nil, &out, pollTimeout)
	return out, err
}

// replay runs an invocation's event again and waits for it.
func (c *client) replay(id string) (invokeResult, error) {
	var out invokeResult
	err := c.call(http.MethodPost, "/invocations/"+url.PathEscape(id)+"/replay", nil, &out, actionTimeout)
	return out, err
}

// invoke runs a function with payload, waiting for it unless async.
func (c *client) invoke(function string, payload json.RawMessage, async bool) (invokeResult, error) {
	body := struct {
		Function string          `json:"function"`
		Payload  json.RawMessage `json:"payload"`
		Async    bool            `json:"async"`
	}{function, payload, async}
	var out invokeResult
	err := c.call(http.MethodPost, "/invoke", body, &out, actionTimeout)
	return out, err
}

// runSchedule fires every schedule rule that targets function and returns
// the request IDs of the invocations.
func (c *client) runSchedule(function string) ([]string, error) {
	var out struct {
		RequestIDs []string `json:"requestIds"`
	}
	err := c.call(http.MethodPost, "/schedules/run", map[string]string{"function": function}, &out, actionTimeout)
	return out.RequestIDs, err
}

// peek lists a queue's messages without receiving them.
func (c *client) peek(queue string) ([]queueMessage, error) {
	var out []queueMessage
	err := c.call(http.MethodGet, "/sqs/peek?"+url.Values{"queue": {queue}}.Encode(), nil, &out, pollTimeout)
	return out, err
}

// send puts a message on a queue and returns its ID.
func (c *client) send(msg sendRequest) (string, error) {
	var out struct {
		MessageID string `json:"messageId"`
	}
	err := c.call(http.MethodPost, "/sqs/send", msg, &out, pollTimeout)
	return out.MessageID, err
}

// purge deletes every message in a queue.
func (c *client) purge(queue string) error {
	return c.call(http.MethodPost, "/sqs/purge", map[string]string{"queue": queue}, nil, pollTimeout)
}

// redrive moves a dead-letter queue's messages back to its source queue and
// returns how many moved, and where.
func (c *client) redrive(queue string) (int, string, error) {
	var out struct {
		Moved int    `json:"moved"`
		To    string `json:"to"`
	}
	err := c.call(http.MethodPost, "/sqs/redrive", map[string]string{"queue": queue}, &out, pollTimeout)
	return out.Moved, out.To, err
}

// outbox lists captured messages of one kind, or all (""), newest first.
func (c *client) outbox(kind string, limit int) ([]outboxItem, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if kind != "" {
		q.Set("kind", kind)
	}
	var out []outboxItem
	err := c.call(http.MethodGet, "/outbox?"+q.Encode(), nil, &out, pollTimeout)
	return out, err
}

// outboxItem returns one captured message with its payload.
func (c *client) outboxItem(id string) (outboxItem, error) {
	var out outboxItem
	err := c.call(http.MethodGet, "/outbox/"+url.PathEscape(id), nil, &out, pollTimeout)
	return out, err
}

// clearOutbox drops captured messages of one kind, or all ("").
func (c *client) clearOutbox(kind string) error {
	path := "/outbox"
	if kind != "" {
		path += "?" + url.Values{"kind": {kind}}.Encode()
	}
	return c.call(http.MethodDelete, path, nil, nil, pollTimeout)
}

// sendWebhook signs a provider webhook and posts it to the local webhook
// function, waiting for its answer.
func (c *client) sendWebhook(req webhookRequest) (webhookResult, error) {
	var out webhookResult
	err := c.call(http.MethodPost, "/webhooks/send", req, &out, actionTimeout)
	return out, err
}

// setHookResponse sets what a catch-all hook answers; status 0 restores the
// default 200.
func (c *client) setHookResponse(name string, status int, body json.RawMessage) error {
	req := struct {
		Name   string          `json:"name"`
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body,omitempty"`
	}{name, status, body}
	return c.call(http.MethodPost, "/hooks/respond", req, nil, pollTimeout)
}

// hubspotObjects lists the local HubSpot's objects of one type.
func (c *client) hubspotObjects(typ string) ([]hubspotObject, error) {
	var out []hubspotObject
	err := c.call(http.MethodGet, "/hubspot/objects?"+url.Values{"type": {typ}}.Encode(), nil, &out, pollTimeout)
	return out, err
}

// hubspotObject returns one object with its associations.
func (c *client) hubspotObject(typ, id string) (hubspotRecord, error) {
	var out hubspotRecord
	err := c.call(http.MethodGet, "/hubspot/objects/"+url.PathEscape(typ)+"/"+url.PathEscape(id), nil, &out, pollTimeout)
	return out, err
}

// stripeIntents lists the local Stripe's PaymentIntents, newest first.
func (c *client) stripeIntents() ([]stripeIntent, error) {
	var raws []json.RawMessage
	if err := c.call(http.MethodGet, "/stripe/intents", nil, &raws, pollTimeout); err != nil {
		return nil, err
	}
	out := make([]stripeIntent, 0, len(raws))
	for _, raw := range raws {
		var intent stripeIntent
		if err := json.Unmarshal(raw, &intent); err != nil {
			return nil, fmt.Errorf("stripe intent: %w", err)
		}
		intent.Raw = raw
		out = append(out, intent)
	}
	return out, nil
}

// setReplayMode changes how a replay service treats requests.
func (c *client) setReplayMode(variable, mode string) error {
	return c.call(http.MethodPost, "/replay/mode", map[string]string{"var": variable, "mode": mode}, nil, pollTimeout)
}

// clearReplay deletes a replay service's recordings.
func (c *client) clearReplay(variable string) error {
	return c.call(http.MethodPost, "/replay/clear", map[string]string{"var": variable}, nil, pollTimeout)
}

// reset empties one stored component, or "all".
func (c *client) reset(component string) error {
	return c.call(http.MethodPost, "/reset", map[string]string{"component": component}, nil, pollTimeout)
}

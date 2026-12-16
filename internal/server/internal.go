package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/semper-aviation/localaws/internal/fragment"
	"github.com/semper-aviation/localaws/internal/increase"
	"github.com/semper-aviation/localaws/internal/traces"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/hooks"
	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/sendgrid"
	"github.com/semper-aviation/localaws/internal/sqs"
	"github.com/semper-aviation/localaws/internal/stacksync"
	"github.com/semper-aviation/localaws/internal/webhooks"
)

//go:embed dashboard.html
var dashboardHTML []byte

// FunctionInfo describes a function and what invokes it.
type FunctionInfo struct {
	Name        string   `json:"name"`
	Stack       string   `json:"stack"`
	Handler     string   `json:"handler"`
	TimeoutSec  int      `json:"timeoutSeconds"`
	Concurrency int      `json:"concurrency"`
	Disabled    bool     `json:"disabled"`
	URL         string   `json:"functionUrl,omitempty"`
	Triggers    []string `json:"triggers"`
}

// RuleInfo describes a schedule or pattern rule.
type RuleInfo struct {
	Name     string    `json:"name"`
	Schedule string    `json:"schedule,omitempty"`
	Enabled  bool      `json:"enabled"`
	NextRun  time.Time `json:"nextRun,omitempty"`
	Targets  []string  `json:"targets"`
}

// Status is the dashboard's, CLI's and TUI's view of everything.
type Status struct {
	BaseURL       string            `json:"baseUrl"`
	Postgres      string            `json:"postgres,omitempty"`
	DataDir       string            `json:"dataDir"`
	Functions     []FunctionInfo    `json:"functions"`
	Queues        []sqs.Stats       `json:"queues"`
	Rules         []RuleInfo        `json:"rules"`
	Buckets       []string          `json:"buckets"`
	S3Root        string            `json:"s3Root"`
	Outbox        map[string]int    `json:"outbox"`
	HubSpotTypes  map[string]int    `json:"hubspotTypes"`
	StripeIntents int               `json:"stripeIntents"`
	Hooks         []HookInfo        `json:"hooks"`
	Replay        []map[string]any  `json:"replay"`
	Components    []string          `json:"components"`
	Webhooks      map[string]string `json:"webhooks"`
	// Egress is every host the intercepted processes contacted, and what
	// became of it; Intercept is nil without an intercept section.
	Egress    []EgressHost   `json:"egress"`
	Intercept *InterceptInfo `json:"intercept,omitempty"`
}

// HookInfo is a catch-all hook and what it answers.
type HookInfo struct {
	Name   string          `json:"name"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
}

func (s *Server) status() Status {
	triggers := map[string][]string{}
	for _, m := range s.mappings {
		triggers[m.Function] = append(triggers[m.Function], "sqs "+m.Queue)
	}
	// Empty lists are [] rather than null: the dashboard iterates them.
	rules := []RuleInfo{}
	for _, r := range s.Bus.Rules() {
		info := RuleInfo{Name: r.Name, Enabled: r.Enabled}
		label := "eventbridge rule " + r.Name
		if r.Schedule != nil {
			info.Schedule = r.Schedule.String()
			info.NextRun = s.Bus.NextRun(r.Name)
			label = "schedule " + r.Schedule.String()
			if !r.Enabled {
				label += " (off)"
			}
		}
		for _, t := range r.Targets {
			if t.Function != "" {
				info.Targets = append(info.Targets, "function "+t.Function)
				triggers[t.Function] = append(triggers[t.Function], label)
			} else {
				info.Targets = append(info.Targets, "queue "+t.Queue)
			}
		}
		rules = append(rules, info)
	}
	functions := []FunctionInfo{}
	for _, spec := range s.Lambda.Specs() {
		info := FunctionInfo{
			Name: spec.Name, Stack: spec.Stack, Handler: spec.Handler,
			TimeoutSec: int(spec.Timeout / time.Second), Concurrency: spec.Concurrency,
			Disabled: spec.Disabled, Triggers: triggers[spec.Name],
		}
		if spec.FunctionURL {
			info.URL = s.FunctionURL(spec.Name)
			info.Triggers = append(info.Triggers, "function URL")
		}
		functions = append(functions, info)
	}
	hookInfos := []HookInfo{}
	for _, name := range s.Hooks.Names() {
		r := s.Hooks.Response(name)
		hookInfos = append(hookInfos, HookInfo{Name: name, Status: r.Status, Body: r.Body})
	}
	buckets, _ := s.S3.Buckets()
	if buckets == nil {
		buckets = []string{}
	}
	return Status{
		BaseURL:       s.Local.BaseURL(),
		Postgres:      s.Postgres,
		DataDir:       s.Local.DataDir,
		Functions:     functions,
		Queues:        s.SQS.Stats(),
		Rules:         rules,
		Buckets:       buckets,
		S3Root:        s.S3.Root(),
		Outbox:        s.Outbox.Counts(),
		HubSpotTypes:  s.HubSpot.Types(),
		StripeIntents: len(s.Stripe.List()),
		Hooks:         hookInfos,
		Replay:        s.Replay.Services(),
		Components:    s.components(),
		Webhooks:      s.webhookFunctions(),
		Egress:        s.egress.Hosts(),
		Intercept:     s.interceptInfo(),
	}
}

// webhookFunctions maps each configured provider to its function's full name.
func (s *Server) webhookFunctions() map[string]string {
	out := map[string]string{}
	for provider, target := range s.Local.Webhooks {
		if name, ok := s.Lambda.Resolve(target.Function); ok {
			out[provider] = name
		}
	}
	return out
}

func decode(r *http.Request, v any) error {
	// ServeHTTP refuses these too; checked here so no handler can drop it.
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		return errors.New("the localaws API takes Content-Type: application/json")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 20*1024*1024))
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return nil
	}
	return json.Unmarshal(body, v)
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/_localaws")
	query := r.URL.Query()
	switch {
	case path == "" || path == "/":
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboardHTML)

	case path == "/api/status":
		writeJSON(w, http.StatusOK, s.status())

	case path == "/api/egress":
		s.serveEgress(w, r)

	// --- invocations
	case path == "/api/invocations":
		limit, _ := strconv.Atoi(query.Get("limit"))
		if limit == 0 {
			limit = 100
		}
		function := query.Get("function")
		if resolved, ok := s.Lambda.Resolve(function); ok && function != "" {
			function = resolved
		}
		records := s.Lambda.History.List(function, limit, query.Get("logs") == "1")
		if records == nil {
			records = []lambda.Record{}
		}
		writeJSON(w, http.StatusOK, records)

	case strings.HasPrefix(path, "/api/invocations/") && strings.HasSuffix(path, "/replay") && r.Method == http.MethodPost:
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/invocations/"), "/replay")
		record, ok := s.Lambda.History.Get(id)
		if !ok {
			writeErr(w, http.StatusNotFound, errNotFound)
			return
		}
		// The full request, not the record's display copy clipped at 64 KiB.
		payload, err := s.Lambda.History.Payload(record.ID)
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		res, err := s.Lambda.Invoke(r.Context(), record.Function, payload, "replay of "+record.ID[:8])
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"requestId": res.RequestID, "failed": res.Failed()})

	case strings.HasPrefix(path, "/api/invocations/"):
		record, ok := s.Lambda.History.Get(strings.TrimPrefix(path, "/api/invocations/"))
		if !ok {
			writeErr(w, http.StatusNotFound, errNotFound)
			return
		}
		writeJSON(w, http.StatusOK, record)

	case path == "/api/invoke" && r.Method == http.MethodPost:
		var req struct {
			Function string          `json:"function"`
			Payload  json.RawMessage `json:"payload"`
			Async    bool            `json:"async"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if len(req.Payload) == 0 {
			req.Payload = json.RawMessage("{}")
		}
		if req.Async {
			if err := s.Lambda.InvokeAsync(req.Function, req.Payload, "localaws (Event)", nil); err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
			writeJSON(w, http.StatusAccepted, map[string]any{"queued": true})
			return
		}
		res, err := s.Lambda.Invoke(r.Context(), req.Function, req.Payload, "localaws")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"requestId": res.RequestID, "failed": res.Failed()})

	// --- schedules
	case path == "/api/schedules/run" && r.Method == http.MethodPost:
		var req struct {
			Function string `json:"function"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		results, err := s.Bus.RunNow(r.Context(), req.Function)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		ids := []string{}
		for _, res := range results {
			ids = append(ids, res.RequestID)
		}
		writeJSON(w, http.StatusOK, map[string]any{"requestIds": ids})

	// --- queues
	case path == "/api/sqs/peek":
		messages, err := s.SQS.Peek(query.Get("queue"), 50)
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		type view struct {
			ID           string `json:"id"`
			Body         string `json:"body"`
			GroupID      string `json:"groupId,omitempty"`
			ReceiveCount int    `json:"receiveCount"`
			SentAt       string `json:"sentAt"`
			Visible      bool   `json:"visible"`
		}
		out := []view{}
		for _, m := range messages {
			out = append(out, view{m.ID, m.Body, m.GroupID, m.ReceiveCount, m.SentAt.Format(time.RFC3339), !time.Now().Before(m.VisibleAt)})
		}
		writeJSON(w, http.StatusOK, out)

	case path == "/api/sqs/send" && r.Method == http.MethodPost:
		var req struct {
			Queue   string `json:"queue"`
			Body    string `json:"body"`
			GroupID string `json:"groupId"`
			DedupID string `json:"dedupId"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		id, err := s.SendMessage(req.Queue, req.Body, req.GroupID, req.DedupID)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"messageId": id})

	case path == "/api/sqs/purge" && r.Method == http.MethodPost:
		var req struct {
			Queue string `json:"queue"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.SQS.Purge(req.Queue); err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"purged": req.Queue})

	case path == "/api/sqs/redrive" && r.Method == http.MethodPost:
		var req struct {
			Queue  string `json:"queue"`
			Target string `json:"target"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		// Each message goes back to the queue it was dead-lettered from; one
		// sent to the dead-letter queue directly goes to its only source queue.
		fallback := ""
		if sources := s.SQS.SourcesOf(req.Queue); len(sources) == 1 {
			fallback = sources[0]
		}
		res, err := s.SQS.Redrive(req.Queue, req.Target, fallback)
		if err != nil {
			status := http.StatusBadRequest
			if e, ok := sqs.AsError(err); ok && e.Code == "QueueDoesNotExist" {
				status = http.StatusNotFound
			}
			writeErr(w, status, err)
			return
		}
		moved, to := 0, make([]string, 0, len(res.Moved))
		for name, n := range res.Moved {
			moved += n
			to = append(to, name)
		}
		sort.Strings(to)
		if len(to) == 0 && fallback != "" {
			to = append(to, fallback)
		}
		if moved == 0 && res.Left > 0 {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%d message(s) in %s have no source queue to go back to; pass a target", res.Left, req.Queue))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"moved": moved, "to": strings.Join(to, ", "), "left": res.Left})

	// --- outbox (mail, slack, sms, push, webhook)
	case path == "/api/outbox" && r.Method == http.MethodDelete:
		s.Outbox.Clear(query.Get("kind"))
		writeJSON(w, http.StatusOK, map[string]any{"cleared": true})

	case path == "/api/outbox":
		limit, _ := strconv.Atoi(query.Get("limit"))
		items := s.Outbox.List(query.Get("kind"), limit)
		for i := range items {
			items[i].Payload = nil
		}
		if items == nil {
			items = []outbox.Item{}
		}
		writeJSON(w, http.StatusOK, items)

	case strings.HasPrefix(path, "/api/outbox/"):
		item, ok := s.Outbox.Get(strings.TrimPrefix(path, "/api/outbox/"))
		if !ok {
			writeErr(w, http.StatusNotFound, errNotFound)
			return
		}
		writeJSON(w, http.StatusOK, item)

	case strings.HasPrefix(path, "/outbox/") && strings.HasSuffix(path, "/html"):
		item, ok := s.Outbox.Get(strings.TrimSuffix(strings.TrimPrefix(path, "/outbox/"), "/html"))
		if !ok || item.Kind != outbox.Mail {
			http.NotFound(w, r)
			return
		}
		var mail sendgrid.Mail
		_ = json.Unmarshal(item.Payload, &mail)
		// Shown in an iframe on the dashboard: the CSP stops any script in the
		// mail from running there, while images and inline styles still render.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src data: https:; style-src 'unsafe-inline'; font-src data: https:")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, mail.HTML())

	// --- webhooks into the local webhook functions
	case path == "/api/webhooks/send" && r.Method == http.MethodPost:
		var req webhooks.Request
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
		defer cancel()
		res, err := s.Webhooks.Send(ctx, req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	// --- the Nylas fake's mailboxes and the inbound email simulator
	case strings.HasPrefix(path, "/api/nylas/"):
		s.nylasInternal(w, r, strings.TrimPrefix(path, "/api/nylas"))

	// --- scenarios
	case path == "/api/scenarios" || strings.HasPrefix(path, "/api/scenarios/"):
		s.scenariosAPI(w, r, strings.TrimPrefix(path, "/api/scenarios"))

	// --- external events (the Events tab)
	case strings.HasPrefix(path, "/api/events"):
		s.events(w, r, strings.TrimPrefix(path, "/api/events"))

	// --- catch-all hooks
	case path == "/api/hooks/respond" && r.Method == http.MethodPost:
		var req HookInfo
		if err := decode(r, &req); err != nil || req.Name == "" {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("name and status are required"))
			return
		}
		if err := s.Hooks.SetResponse(req.Name, hooks.Response{Status: req.Status, Body: req.Body}); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, s.Hooks.Response(req.Name))

	// --- hubspot (the sync's routes first: the editor's prefix would take them)
	case path == "/api/hubspot/sync" && r.Method == http.MethodGet:
		if s.Sync == nil {
			writeJSON(w, http.StatusOK, stacksync.Status{Reason: s.syncOff, Tables: []stacksync.TableStatus{}, Failing: []stacksync.Failure{}, Recent: []stacksync.Op{}})
			return
		}
		limit, _ := strconv.Atoi(query.Get("limit"))
		writeJSON(w, http.StatusOK, s.Sync.Status(limit))

	case path == "/api/hubspot/sync/import" && r.Method == http.MethodPost:
		if s.Sync == nil {
			writeErr(w, http.StatusConflict, fmt.Errorf("the HubSpot sync is off: %s", s.syncOff))
			return
		}
		imported, err := s.Sync.Import(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "imported": imported})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"imported": imported})

	case path == "/api/hubspot/sync/export" && r.Method == http.MethodPost:
		if s.Sync == nil {
			writeErr(w, http.StatusConflict, fmt.Errorf("the HubSpot sync is off: %s", s.syncOff))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"queued": s.Sync.Export()})

	case strings.HasPrefix(path, "/api/hubspot/"):
		s.hubspotAPI(w, r, strings.TrimPrefix(path, "/api/hubspot"))

	// --- fragment
	case path == "/api/fragment":
		writeJSON(w, http.StatusOK, s.Fragment.Summary())

	case path == "/api/fragment/payins" && r.Method == http.MethodPost:
		var req fragment.Payin
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		tx, err := s.Fragment.PaymentArrives(req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)

	case path == "/api/fragment/seed" && r.Method == http.MethodPost:
		var req fragment.SeedRequest
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		res, err := s.Fragment.Seed(req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	case path == "/api/fragment/ledger/entries" && r.Method == http.MethodPost:
		var req fragment.LedgerEntryRequest
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		entry, err := s.Fragment.PostEntry(req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, entry)

	// The Billing API without a token, for scenarios and the CLI.
	case strings.HasPrefix(path, "/api/fragment/billing/"):
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		status, body := s.Fragment.Billing(r.Method, strings.TrimPrefix(r.URL.EscapedPath(), "/_localaws/api/fragment/billing"), raw)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)

	// --- traces
	case path == "/api/traces" && r.Method == http.MethodGet:
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		writeJSON(w, http.StatusOK, s.Traces.List(traces.ListOptions{Query: q.Get("q"), Service: q.Get("service"), ErrorsOnly: q.Get("errors") == "1", Limit: limit}))

	case strings.HasPrefix(path, "/api/traces/") && r.Method == http.MethodGet:
		d, ok := s.Traces.Get(strings.TrimPrefix(path, "/api/traces/"))
		if !ok {
			writeErr(w, http.StatusNotFound, fmt.Errorf("no trace %s", strings.TrimPrefix(path, "/api/traces/")))
			return
		}
		if r.URL.Query().Get("format") == "text" {
			writeJSON(w, http.StatusOK, map[string]string{"text": traces.Text(d)})
			return
		}
		writeJSON(w, http.StatusOK, d)

	// --- increase
	case path == "/api/increase":
		writeJSON(w, http.StatusOK, s.Increase.Summary())

	case path == "/api/increase/seed" && r.Method == http.MethodPost:
		var req increase.Seed
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		s.Increase.SeedNow(req)
		writeJSON(w, http.StatusOK, s.Increase.Summary())

	case path == "/api/increase/inbound" && r.Method == http.MethodPost:
		var req increase.Inbound
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		out, err := s.Increase.Arrive(req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, out)

	case path == "/api/increase/fund" && r.Method == http.MethodPost:
		var req struct {
			AccountID string `json:"accountId"`
			Amount    int64  `json:"amount"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		out, err := s.Increase.Fund(req.AccountID, req.Amount)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, out)

	// Increase's API without a key (simulations included), for scenarios and
	// the CLI.
	case strings.HasPrefix(path, "/api/increase/api/"):
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		status, body := s.Increase.Call(r.Method, strings.TrimPrefix(path, "/api/increase/api"), r.URL.Query(), raw)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)

	// --- opensearch
	case path == "/api/opensearch":
		writeJSON(w, http.StatusOK, map[string]any{"indexes": s.OpenSearch.Summary()})

	// --- dineup
	case path == "/api/dineup":
		writeJSON(w, http.StatusOK, map[string]any{"flights": s.DineUp.Flights(), "uncatered": s.DineUp.Uncatered()})

	case path == "/api/dineup/airports" && r.Method == http.MethodPost:
		var req struct {
			Code    string `json:"code"`
			Catered bool   `json:"catered"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.DineUp.SetCatered(req.Code, req.Catered); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"uncatered": s.DineUp.Uncatered()})

	// --- checkout.com
	case path == "/api/checkout":
		writeJSON(w, http.StatusOK, s.Checkout.Summary())

	case path == "/api/checkout/next" && r.Method == http.MethodPost:
		var req struct {
			Outcomes []string `json:"outcomes"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.Checkout.Next(req.Outcomes...); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"queued": req.Outcomes})

	// A card token as Flow makes one in the browser, for a harness standing in
	// for the card form.
	case path == "/api/checkout/token" && r.Method == http.MethodPost:
		var req struct {
			Card    string `json:"card"`
			Outcome string `json:"outcome"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, s.Checkout.MintToken(req.Card, req.Outcome))

	case path == "/api/checkout/expire" && r.Method == http.MethodPost:
		var req struct {
			PaymentID string    `json:"paymentId"`
			At        time.Time `json:"at"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.Checkout.Expire(req.PaymentID, req.At); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"paymentId": req.PaymentID, "expires_on": req.At})

	// Checkout.com's API without a key, for scenarios and the CLI.
	case strings.HasPrefix(path, "/api/checkout/api/"):
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		status, body := s.Checkout.Call(r.Method, strings.TrimPrefix(path, "/api/checkout/api"), r.URL.Query(), raw, r.Header.Get("Cko-Idempotency-Key"))
		if body != nil {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)

	// --- stripe
	case path == "/api/stripe/intents":
		writeJSON(w, http.StatusOK, s.Stripe.List())

	case path == "/api/stripe/next" && r.Method == http.MethodPost:
		var req struct {
			Outcome string `json:"outcome"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.Stripe.SetNext(req.Outcome); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"outcome": req.Outcome})

	case path == "/api/stripe/next":
		var next any // null when the tokens decide
		if n := s.Stripe.Next(); n != "" {
			next = n
		}
		writeJSON(w, http.StatusOK, map[string]any{"outcome": next})

	// --- replay
	case path == "/api/replay/mode" && r.Method == http.MethodPost:
		var req struct {
			Var  string `json:"var"`
			Mode string `json:"mode"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.Replay.SetMode(req.Var, req.Mode); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, s.Replay.Services())

	case path == "/api/replay/fail" && r.Method == http.MethodPost:
		var req struct {
			Var    string `json:"var"`
			Status int    `json:"status"`
			Count  int    `json:"count"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.Replay.Fail(req.Var, req.Status, req.Count); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, s.Replay.Services())

	case path == "/api/replay/clear" && r.Method == http.MethodPost:
		var req struct {
			Var string `json:"var"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		// An empty name would delete every recording; that takes "all".
		if req.Var == "" {
			writeErr(w, http.StatusBadRequest, fmt.Errorf(`var is required (a replay variable, or "all")`))
			return
		}
		if err := s.Replay.Clear(req.Var); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, s.Replay.Services())

	// --- persistence
	case path == "/api/reset" && r.Method == http.MethodPost:
		var req struct {
			Component string `json:"component"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if req.Component == "" {
			writeErr(w, http.StatusBadRequest, fmt.Errorf(`component is required (a component, or "all")`))
			return
		}
		var err error
		switch {
		case req.Component != "all" && !slices.Contains(Components, req.Component):
			err = errUnknownComponent(req.Component)
		case req.Component == "s3":
			err = s.resetS3()
		case req.Component == "all":
			if err = s.State.Reset("all"); err == nil {
				err = s.resetS3()
			}
		default:
			err = s.State.Reset(req.Component)
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"reset": req.Component, "components": s.components()})

	default:
		writeErr(w, http.StatusNotFound, errNotFound)
	}
}

// Components are what `localaws reset` empties: the saved state components
// New registers, plus the S3 objects.
var Components = []string{"checkout", "dineup", "fragment", "hooks", "hubspot", "increase", "invocations", "nylas", "opensearch", "outbox", "persona", "plaid", "replay", "s3", "sqs", "stacksync", "stripe", "traces"}

func errUnknownComponent(name string) error {
	return fmt.Errorf("no component %q (have %s)", name, strings.Join(Components, ", "))
}

func (s *Server) components() []string {
	names := append(s.State.Names(), "s3")
	sort.Strings(names)
	return names
}

// resetS3 deletes every object, and the buckets the manifest does not
// declare.
func (s *Server) resetS3() error {
	declared := map[string]bool{}
	for _, b := range s.Manifest.Buckets {
		declared[b.Name] = true
	}
	buckets, err := s.S3.Buckets()
	if err != nil {
		return err
	}
	for _, b := range buckets {
		keys, err := s.S3.Keys(b)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if _, err := s.S3.Delete(b, k); err != nil {
				return err
			}
		}
		if !declared[b] {
			if err := s.S3.DeleteBucket(b); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(filepath.Join(s.S3.Root(), ".uploads"))
}

// ResetOffline does what the reset endpoint does, on the files of a stopped
// server. Like the endpoint it keeps the remembered replay upstreams: the
// env files may already point at localaws, leaving it no other record of
// where the real services are.
func ResetOffline(local *config.Local, component string) error {
	if component != "all" && !slices.Contains(Components, component) {
		return errUnknownComponent(component)
	}
	stateDir := filepath.Join(local.DataDir, "state")
	if component == "all" {
		entries, err := os.ReadDir(stateDir)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, e := range entries {
			if path := filepath.Join(stateDir, e.Name()); path != UpstreamsFile(local) {
				if err := os.RemoveAll(path); err != nil {
					return err
				}
			}
		}
	} else if component != "s3" {
		for _, path := range []string{filepath.Join(stateDir, component+".json"), filepath.Join(stateDir, component+".json.unreadable")} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	// Recordings and objects live outside the state directory.
	if component == "all" || component == "replay" {
		if err := os.RemoveAll(filepath.Join(local.DataDir, "replay")); err != nil {
			return err
		}
	}
	if component == "all" || component == "nylas" {
		if err := os.RemoveAll(filepath.Join(local.DataDir, "nylas")); err != nil {
			return err
		}
	}
	if component == "all" || component == "s3" {
		if err := os.RemoveAll(filepath.Join(local.DataDir, "s3")); err != nil {
			return err
		}
	}
	return nil
}

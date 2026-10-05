package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/scenarios"
	"github.com/semper-aviation/localaws/internal/sqs"
	"github.com/semper-aviation/localaws/internal/webhooks"
)

// newScenarios builds the runner. Its SQL runs on the bridge's database, so
// it has none when the bridge is off.
func (s *Server) newScenarios(opts Options) *scenarios.Runner {
	db := scenarios.DB{AllowedHosts: s.Local.Postgres.AllowedHosts}
	switch {
	case s.bridge != nil:
		db.URL = s.bridge.URL
	case opts.NoPostgres:
		db.Off = "serve --no-postgres turned the Postgres bridge off"
	case s.Local.Postgres.Enabled != nil && !*s.Local.Postgres.Enabled:
		db.Off = "postgres.enabled is false in localaws.json"
	default:
		db.Off = "set postgres.url in localaws.json, or POSTGRES_HOST in the env files"
	}
	return scenarios.New(s.Local.Scenarios, scenarios.Deps{
		DB:       db,
		Lambda:   s.Lambda,
		Queues:   s,
		Webhooks: webhookSender{s.Webhooks},
		History:  s.Lambda.History,
		BaseURL:  s.Local.BaseURL(),
	})
}

// SendMessage puts a message on a queue as the dashboard does: a FIFO
// queue's group and deduplication IDs default.
func (s *Server) SendMessage(queue, body, groupID, dedupID string) (string, error) {
	in := sqs.SendInput{Body: body, GroupID: groupID, DeduplicationID: dedupID}
	if strings.HasSuffix(queue, ".fifo") {
		if in.GroupID == "" {
			in.GroupID = "localaws"
		}
		if in.DeduplicationID == "" {
			in.DeduplicationID = outbox.NewID(8)
		}
	}
	out, err := s.SQS.Send(queue, in)
	return out.MessageID, err
}

// webhookSender hands a scenario's webhook step to the webhook sender: with
// an action, as the Events tab runs it (/api/events/send), else as
// /api/webhooks/send would.
type webhookSender struct{ sender *webhooks.Sender }

func (w webhookSender) SendWebhook(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var req struct {
		webhooks.Request
		Action string `json:"action"`
		// Fields shadows Request's so a template that became a number (a
		// row's id) is still a field value.
		Fields map[string]any `json:"fields"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, err
	}
	fields := map[string]string{}
	if req.Action != "" {
		fields = webhooks.FormDefaults(w.sender.Catalog(), req.Provider, req.Action)
	}
	for k, v := range req.Fields {
		switch v := v.(type) {
		case nil:
		case string:
			fields[k] = v
		default:
			text, _ := json.Marshal(v)
			fields[k] = string(text)
		}
	}
	if req.Action != "" {
		if req.Event != "" || req.Ref != "" || len(req.Body) > 0 || req.Function != "" {
			return nil, errors.New("a webhook step with an action takes only provider, action and fields (the Events tab's form)")
		}
		res, err := w.sender.Act(ctx, webhooks.ActRequest{Provider: req.Provider, Action: req.Action, Fields: fields})
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	}
	req.Request.Fields = fields
	res, err := w.sender.Send(ctx, req.Request)
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

// scenarioView is a scenario as the API lists it.
type scenarioView struct {
	Name        string      `json:"name"`
	Title       string      `json:"title,omitempty"`
	Description string      `json:"description,omitempty"`
	Params      []paramView `json:"params"`
	Steps       []stepView  `json:"steps"`
}

type paramView struct {
	Name     string             `json:"name"`
	Label    string             `json:"label,omitempty"`
	Default  string             `json:"default,omitempty"`
	Required bool               `json:"required,omitempty"`
	Choices  []scenarios.Choice `json:"choices"`
	// HasQuery says the choices also come from a query, which only GET
	// /api/scenarios/<name> runs.
	HasQuery     bool   `json:"hasQuery,omitempty"`
	ChoicesError string `json:"choicesError,omitempty"`
}

type stepView struct {
	Index int            `json:"index"`
	ID    string         `json:"id,omitempty"`
	Kind  string         `json:"kind"`
	Title string         `json:"title"`
	Step  scenarios.Step `json:"step"`
}

func viewScenario(sc scenarios.Scenario) scenarioView {
	v := scenarioView{Name: sc.Name, Title: sc.Title, Description: sc.Description, Params: []paramView{}, Steps: []stepView{}}
	for _, p := range sc.Params {
		choices := append([]scenarios.Choice{}, p.Choices...)
		v.Params = append(v.Params, paramView{Name: p.Name, Label: p.Label, Default: string(p.Default), Required: p.Required, Choices: choices, HasQuery: p.Query != ""})
	}
	for i, step := range sc.Steps {
		v.Steps = append(v.Steps, stepView{Index: i, ID: step.ID, Kind: step.Kind(), Title: step.Summary(), Step: step})
	}
	return v
}

// scenariosAPI serves /_localaws/api/scenarios…; rest is the path after it.
func (s *Server) scenariosAPI(w http.ResponseWriter, r *http.Request, rest string) {
	switch {
	case rest == "" && r.Method == http.MethodGet:
		out := []scenarioView{}
		for _, sc := range s.Scenarios.Scenarios() {
			out = append(out, viewScenario(sc))
		}
		writeJSON(w, http.StatusOK, out)

	case rest == "/runs" && r.Method == http.MethodGet:
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		writeJSON(w, http.StatusOK, s.Scenarios.Runs(r.URL.Query().Get("scenario"), limit))

	case strings.HasPrefix(rest, "/runs/"):
		id, action, _ := strings.Cut(strings.TrimPrefix(rest, "/runs/"), "/")
		switch {
		case action == "" && r.Method == http.MethodGet:
			run, ok := s.Scenarios.Get(id)
			if !ok {
				writeErr(w, http.StatusNotFound, scenarios.ErrUnknownRun)
				return
			}
			writeJSON(w, http.StatusOK, run)
		case action == "cancel" && r.Method == http.MethodPost:
			if err := s.Scenarios.Cancel(id); err != nil {
				writeErr(w, http.StatusNotFound, err)
				return
			}
			run, _ := s.Scenarios.Get(id)
			writeJSON(w, http.StatusOK, run)
		default:
			writeErr(w, http.StatusNotFound, errNotFound)
		}

	case strings.HasPrefix(rest, "/"):
		name, action, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
		sc, ok := s.Scenarios.Scenarios().Find(name)
		if !ok {
			writeErr(w, http.StatusNotFound, errors.New("no scenario "+strconv.Quote(name)+" in localaws.json"))
			return
		}
		switch {
		case action == "" && r.Method == http.MethodGet:
			v := viewScenario(sc)
			for i, p := range sc.Params {
				if p.Query == "" {
					continue
				}
				choices, err := s.Scenarios.Choices(r.Context(), p)
				if err != nil {
					v.Params[i].ChoicesError = err.Error()
					continue
				}
				v.Params[i].Choices = append(v.Params[i].Choices, choices...)
			}
			writeJSON(w, http.StatusOK, v)
		case action == "run" && r.Method == http.MethodPost:
			var req struct {
				Params map[string]scenarios.Scalar `json:"params"`
				DryRun bool                        `json:"dryRun"`
			}
			if err := decode(r, &req); err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
			params := make(map[string]string, len(req.Params))
			for k, v := range req.Params {
				params[k] = string(v)
			}
			run, err := s.Scenarios.Start(sc.Name, params, req.DryRun)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
			writeJSON(w, http.StatusAccepted, run)
		default:
			writeErr(w, http.StatusNotFound, errNotFound)
		}

	default:
		writeErr(w, http.StatusNotFound, errNotFound)
	}
}

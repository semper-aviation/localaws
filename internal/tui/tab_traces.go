package tui

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// tracesOverview is GET /_localaws/api/traces.
type tracesOverview struct {
	Stats struct {
		Exports   int64  `json:"exports"`
		Rejected  int64  `json:"rejected"`
		LastError string `json:"lastError"`
	} `json:"stats"`
	Kept   int `json:"kept"`
	Traces []struct {
		TraceID    string  `json:"traceId"`
		Name       string  `json:"name"`
		Service    string  `json:"service"`
		Start      string  `json:"start"`
		DurationMs float64 `json:"durationMs"`
		SpanCount  int     `json:"spanCount"`
		Errors     int     `json:"errors"`
		HTTPStatus int64   `json:"httpStatus"`
		Root       bool    `json:"root"`
	} `json:"traces"`
}

// tracesTab lists the traces the app exported, newest first; enter shows
// one as a tree of spans, refreshing as late spans arrive.
type tracesTab struct{}

func (tracesTab) name() string { return "Traces" }
func (tracesTab) empty() string {
	return "No traces. An app sends them by exporting OTLP to a host intercept.hosts maps to traces."
}

func (tracesTab) columns() []column {
	return []column{
		{title: "Start", width: 8, tone: mutedTone},
		{title: "Duration", width: 9, right: true},
		{title: "Spans", width: 5, right: true},
		{title: "Errors", width: 6, right: true},
		{title: "HTTP", width: 4, tone: httpTone},
		{title: "Service", width: 14, flex: 1, tone: mutedTone},
		{title: "Name", width: 24, flex: 3},
	}
}

func (tracesTab) fetch(*serverStatus) func(*client) ([]row, error) {
	return func(c *client) ([]row, error) {
		var o tracesOverview
		if err := c.call(http.MethodGet, "/traces?limit=200", nil, &o, pollTimeout); err != nil {
			return nil, err
		}
		rows := make([]row, 0, len(o.Traces))
		for _, t := range o.Traces {
			start, _ := time.Parse(time.RFC3339Nano, t.Start)
			status := ""
			if t.HTTPStatus != 0 {
				status = strconv.FormatInt(t.HTTPStatus, 10)
			}
			errs := ""
			if t.Errors > 0 {
				errs = strconv.Itoa(t.Errors)
			}
			name := t.Name
			if !t.Root {
				name += " (no root yet)"
			}
			rows = append(rows, row{id: t.TraceID, item: t.TraceID, cells: []string{
				clock(start), duration(int64(math.Round(t.DurationMs))), strconv.Itoa(t.SpanCount), errs, status, orDash(t.Service), name,
			}})
		}
		return rows, nil
	}
}

func (tracesTab) caption(*serverStatus) string {
	return "Spans the app exported over OTLP, caught here. A log line's trace_id finds its trace."
}

func (tracesTab) open(r row) *detail {
	id := r.item.(string)
	return &detail{title: "trace " + short(id), row: r, load: func(c *client) (string, error) {
		var out struct {
			Text string `json:"text"`
		}
		if err := c.call(http.MethodGet, "/traces/"+url.PathEscape(id)+"?format=text", nil, &out, pollTimeout); err != nil {
			return "", fmt.Errorf("trace %s: %w", short(id), err)
		}
		return out.Text, nil
	}}
}

func (tracesTab) keys() []action { return nil }

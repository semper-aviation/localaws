package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

const tracesUsage = `usage:
  localaws traces [ls] [--q text] [--service name] [--errors] [--limit n]
      the traces the app exported, newest first (--q matches any span's name or the trace id)
  localaws traces show <trace id> [--json]   one trace: its spans as a tree, then each span's attributes`

func (c *client) traces(args []string) error {
	if len(args) > 0 && args[0] == "show" {
		flags, rest := splitFlags(args[1:])
		if len(rest) != 1 {
			return errors.New(tracesUsage)
		}
		id := url.PathEscape(strings.ToLower(rest[0]))
		if flags["json"] == "true" {
			var raw []byte
			if _, err := c.do("GET", "/_localaws/api/traces/"+id, nil, nil, &raw); err != nil {
				return err
			}
			fmt.Println(prettyJSON(raw))
			return nil
		}
		var out struct{ Text string }
		if err := c.get("/_localaws/api/traces/"+id+"?format=text", &out); err != nil {
			return err
		}
		fmt.Println(out.Text)
		return nil
	}
	if len(args) > 0 && args[0] == "ls" {
		args = args[1:]
	}
	flags, rest := splitFlags(args, "q", "service", "limit")
	if len(rest) > 0 {
		return errors.New(tracesUsage)
	}
	q := url.Values{}
	for _, name := range []string{"q", "service", "limit"} {
		if flags[name] != "" {
			q.Set(name, flags[name])
		}
	}
	if flags["errors"] == "true" {
		q.Set("errors", "1")
	}
	var o struct {
		Stats struct {
			Exports, Spans, Rejected, DroppedTraces int64
			LastExport, LastError                   string
		}
		Kept, Max int
		Traces    []struct {
			TraceID, Name, Service, Start string
			DurationMs                    float64
			SpanCount, Errors             int
			HTTPStatus                    int64
			Root                          bool
		}
	}
	if err := c.get("/_localaws/api/traces?"+q.Encode(), &o); err != nil {
		return err
	}
	summary := fmt.Sprintf("%d traces kept (at most %d) · %d exports · %d spans", o.Kept, o.Max, o.Stats.Exports, o.Stats.Spans)
	if o.Stats.LastExport != "" {
		if t, err := time.Parse(time.RFC3339, o.Stats.LastExport); err == nil {
			summary += " · last export " + t.Local().Format("15:04:05")
		}
	}
	if o.Stats.Rejected > 0 {
		summary += fmt.Sprintf(" · %d refused, last: %s", o.Stats.Rejected, o.Stats.LastError)
	}
	fmt.Println(summary)
	if len(o.Traces) == 0 {
		if o.Kept == 0 {
			fmt.Println("No traces yet. An app sends them by exporting OTLP to a host intercept.hosts maps to \"traces\".")
		} else {
			fmt.Println("No trace matches.")
		}
		return nil
	}
	fmt.Println()
	return table("START\tDURATION\tSPANS\tERRORS\tHTTP\tSERVICE\tNAME\tTRACE", func(w *tabwriter.Writer) {
		for _, t := range o.Traces {
			start := "-"
			if at, err := time.Parse(time.RFC3339Nano, t.Start); err == nil {
				start = at.Local().Format("15:04:05.000")
			}
			status := "-"
			if t.HTTPStatus != 0 {
				status = strconv.FormatInt(t.HTTPStatus, 10)
			}
			name := t.Name
			if !t.Root {
				name += " (no root yet)"
			}
			fmt.Fprintf(w, "%s\t%.1f ms\t%d\t%d\t%s\t%s\t%s\t%s\n", start, t.DurationMs, t.SpanCount, t.Errors, status, t.Service, name, t.TraceID)
		}
	})
}

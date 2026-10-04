package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/semper-aviation/localaws/internal/lambda"
)

func (c *client) summary() error {
	s, err := c.status()
	if err != nil {
		return err
	}
	fmt.Printf("localaws at %s — state in %s\n", s.BaseURL, s.DataDir)
	if s.Postgres != "" {
		fmt.Printf("postgres triggers: %s\n", s.Postgres)
	} else {
		fmt.Println("postgres triggers: off")
	}
	visible, inFlight := 0, 0
	for _, q := range s.Queues {
		visible += q.Visible
		inFlight += q.InFlight
	}
	var records []lambda.Record
	_ = c.get("/_localaws/api/invocations?limit=1000", &records)
	failed := 0
	for _, r := range records {
		if r.Status == "error" {
			failed++
		}
	}
	fmt.Printf("functions: %d · invocations kept: %d (%d failed)\n", len(s.Functions), len(records), failed)
	fmt.Printf("queues: %d · messages visible %d, in flight %d\n", len(s.Queues), visible, inFlight)
	parts := make([]string, 0, len(outboxKinds))
	for _, k := range outboxKinds {
		parts = append(parts, fmt.Sprintf("%s %d", k, s.Outbox[k]))
	}
	fmt.Printf("outbox: %s\n", strings.Join(parts, " · "))
	types := make([]string, 0, len(s.HubSpotTypes))
	for t, n := range s.HubSpotTypes {
		types = append(types, fmt.Sprintf("%s %d", t, n))
	}
	sort.Strings(types)
	if len(types) == 0 {
		types = []string{"empty"}
	}
	fmt.Printf("hubspot: %s · stripe intents: %d\n", strings.Join(types, " · "), s.StripeIntents)
	fmt.Printf("recorded partner APIs: %d · buckets: %d\n", len(s.Replay), len(s.Buckets))
	return nil
}

func (c *client) functions() error {
	s, err := c.status()
	if err != nil {
		return err
	}
	return table("FUNCTION\tTRIGGERS", func(w *tabwriter.Writer) {
		for _, f := range s.Functions {
			triggers := strings.Join(f.Triggers, "; ")
			if triggers == "" {
				triggers = "-"
			}
			if f.Disabled {
				triggers += " (disabled)"
			}
			fmt.Fprintf(w, "%s\t%s\n", f.Name, triggers)
		}
	})
}

func (c *client) invoke(args []string) error {
	flags, positional := splitFlags(args)
	if len(positional) == 0 {
		return errors.New("usage: localaws invoke <function> [json|@file] [--event]")
	}
	body := []byte("{}")
	if len(positional) > 1 {
		var err error
		if body, err = readPayload(positional[1]); err != nil {
			return err
		}
	}
	headers := map[string]string{"X-Amz-Log-Type": "Tail"}
	if flags["event"] != "" {
		headers["X-Amz-Invocation-Type"] = "Event"
	}
	var raw []byte
	res, err := c.do("POST", "/2015-03-31/functions/"+url.PathEscape(positional[0])+"/invocations", bytes.NewReader(body), headers, &raw)
	if err != nil {
		return err
	}
	if flags["event"] != "" {
		fmt.Println("queued (Event); follow it with `localaws logs " + positional[0] + "`")
		return nil
	}
	if logs, err := base64.StdEncoding.DecodeString(res.Header.Get("X-Amz-Log-Result")); err == nil && len(logs) > 0 {
		fmt.Fprintln(os.Stderr, string(logs))
		fmt.Fprintln(os.Stderr, "---")
	}
	fmt.Println(prettyJSON(raw))
	if res.Header.Get("X-Amz-Function-Error") != "" {
		return errInvocationFailed
	}
	return nil
}

func (c *client) logs(args []string) error {
	flags, positional := splitFlags(args, "n")
	if len(positional) == 1 && looksLikeRequestID(positional[0]) {
		return c.printInvocation(positional[0])
	}
	limit := 20
	if n := flags["n"]; n != "" {
		fmt.Sscan(n, &limit)
	}
	path := fmt.Sprintf("/_localaws/api/invocations?limit=%d", limit)
	if len(positional) == 1 {
		path += "&function=" + url.QueryEscape(positional[0])
	}
	var records []lambda.Record
	if err := c.get(path, &records); err != nil {
		return err
	}
	return table("TIME\tREQUEST\tFUNCTION\tSTATUS\tMS\tSOURCE", func(w *tabwriter.Writer) {
		for _, r := range records {
			status := r.Status
			if r.ErrorType != "" {
				status += " " + r.ErrorType
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\n", shortTime(r.Enqueued), r.ID[:8], r.Function, status, r.DurationMS, r.Source)
		}
	})
}

// errInvocationFailed makes rerun and schedule run exit non-zero, as invoke
// does, when the function failed.
var errInvocationFailed = errors.New("the function returned an error")

func (c *client) printInvocation(id string) error {
	_, err := c.showInvocation(id)
	return err
}

// showInvocation prints one invocation and returns it.
func (c *client) showInvocation(id string) (lambda.Record, error) {
	var r lambda.Record
	if err := c.get("/_localaws/api/invocations/"+id, &r); err != nil {
		return r, err
	}
	fmt.Printf("%s  %s  %s  %s  %dms\n", r.ID, r.Function, r.Status, r.Source, r.DurationMS)
	if r.ErrorType != "" {
		fmt.Printf("%s: %s\n", r.ErrorType, r.ErrorMessage)
	}
	fmt.Println("\n--- event\n" + prettyJSON([]byte(r.Request)))
	fmt.Println("\n--- logs\n" + strings.Join(r.Logs, "\n"))
	fmt.Println("\n--- response\n" + prettyJSON([]byte(r.Response)))
	return r, nil
}

func (c *client) rerun(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: localaws rerun <request-id>")
	}
	var out struct {
		RequestID string `json:"requestId"`
	}
	if err := c.post("/_localaws/api/invocations/"+args[0]+"/replay", nil, &out); err != nil {
		return err
	}
	r, err := c.showInvocation(out.RequestID)
	if err != nil {
		return err
	}
	if r.Status == "error" {
		return errInvocationFailed
	}
	return nil
}

func looksLikeRequestID(s string) bool {
	if len(s) < 8 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef-", r) {
			return false
		}
	}
	return true
}

func (c *client) url(args []string, environment string) error {
	if len(args) != 1 {
		return errors.New("usage: localaws url <function>")
	}
	s, err := c.status()
	if err != nil {
		return err
	}
	for _, f := range s.Functions {
		if f.Name == args[0] || f.Name == args[0]+"-"+environment {
			if f.URL == "" {
				return fmt.Errorf("%s has no function URL", f.Name)
			}
			fmt.Println(f.URL)
			return nil
		}
	}
	return fmt.Errorf("unknown function %s", args[0])
}

func (c *client) schedule(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		s, err := c.status()
		if err != nil {
			return err
		}
		return table("SCHEDULE\tON\tNEXT RUN\tTARGETS", func(w *tabwriter.Writer) {
			for _, r := range s.Rules {
				if r.Schedule == "" {
					continue
				}
				next := "-"
				if r.Enabled && !r.NextRun.IsZero() {
					next = r.NextRun.Local().Format("Jan 2 15:04")
				}
				fmt.Fprintf(w, "%s\t%v\t%s\t%s\n", r.Schedule, r.Enabled, next, strings.Join(r.Targets, ", "))
			}
		})
	}
	if args[0] != "run" || len(args) != 2 {
		return errors.New("usage: localaws schedule ls | run <function>")
	}
	var out struct {
		RequestIDs []string `json:"requestIds"`
	}
	if err := c.post("/_localaws/api/schedules/run", map[string]string{"function": args[1]}, &out); err != nil {
		return err
	}
	failed := 0
	for _, id := range out.RequestIDs {
		r, err := c.showInvocation(id)
		if err != nil {
			return err
		}
		if r.Status == "error" {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d invocation(s) failed", failed, len(out.RequestIDs))
	}
	return nil
}
